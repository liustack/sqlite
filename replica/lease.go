// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/replica/internal/s3"
)

// Lease makes one machine at a time the writer of the database: the one
// that holds a lease in the store, renewed every 10 seconds. Start waits
// for the lease while another machine holds it, so that a new machine
// takes over only once the old one has stopped or has not renewed for 30
// seconds. A machine that cannot renew it for 25 seconds, such as while
// the store is down, refuses writes to the database (ErrLeaseLost) until it
// renews: reads go on. Without Lease, two machines that replicate to one
// replica find out at their first upload, and the one that loses stops
// uploading.
//
// It costs about 260,000 requests a month for each database, and the store
// must support If-Match. Use it when a second machine writing must never
// happen, not even for seconds.
func Lease() Option { return func(o *options) { o.lease = true } }

// ErrLeaseLost is under the error of a write to a database whose machine
// does not hold the lease of its replica now (Lease).
var ErrLeaseLost = replhook.ErrLeaseLost

// A LeaseLostError is the error of a write refused because this machine
// does not hold the lease of the replica now. errors.Is(err, ErrLeaseLost)
// holds.
type LeaseLostError = replhook.LeaseLostError

// A LeaseHeldError is the error of Start when another machine held the
// lease of the replica (Lease) until ctx ended. errors.Is(err,
// ErrConflict) holds.
type LeaseHeldError struct {
	URL        string        // of the replica
	Owner      string        // host:pid of the holder, as lock.json says
	Generation int64         // of the lease
	Renewed    time.Duration // how long ago this machine last saw it renewed
}

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("replica: %s is leased by %s (generation %d), renewed %s ago: it was not released before the context ended",
		e.URL, e.Owner, e.Generation, e.Renewed.Round(time.Second))
}

func (e *LeaseHeldError) Unwrap() error { return ErrConflict }

// leaseName is the object of the lease in the replica's path, as
// Litestream's leaser names it: two tools that take a lease of one path
// keep each other out.
const leaseName = "lock.json"

// leaseRecord is lock.json, in the format of Litestream's Lease.
type leaseRecord struct {
	// Generation goes up by one at each takeover, and stays at a renewal.
	Generation int64 `json:"generation"`
	// ExpiresAt is the clock of the machine that wrote it plus the TTL,
	// for people and for Litestream: this package never reads it to tell
	// whether a lease ended.
	ExpiresAt time.Time `json:"expires_at"`
	Owner     string    `json:"owner,omitempty"` // host:pid, "" once released
}

// released says the record is a lease let go: expired at the epoch, with
// no owner. Litestream reads it as expired too.
func (r leaseRecord) released() bool { return r.Owner == "" && r.ExpiresAt.Unix() <= 0 }

// leaseTiming is how long a lease lasts and how often it is renewed and
// looked at. Tests shorten the waits.
type leaseTiming struct {
	ttl    time.Duration // a lease not renewed for that long may be taken
	renew  time.Duration // between renewals
	margin time.Duration // writes stop that long before ttl after the last renewal sent
	poll   time.Duration // between two looks of a machine that waits, and two tries of a renewal that failed
	tell   time.Duration // between two EventLeaseWait
}

var defaultLeaseTiming = leaseTiming{ttl: 30 * time.Second, renew: 10 * time.Second, margin: 5 * time.Second, poll: 2 * time.Second, tell: 30 * time.Second}

// A lease is the lease of the replica of a database, taken by the process
// of this machine that holds the lock of its staging. Its time is measured
// on this machine's clock alone (replhook.Clock), never by comparing with
// another machine's: a machine that waits takes over once the ETag of the
// lease has not changed for ttl, and the holder stops writes ttl - margin
// after it sent the last renewal that went through, which is before.
type lease struct {
	client *s3.Client
	key    string // of lock.json
	url    string // of the replica, for errors
	db     string
	owner  string
	t      leaseTiming
	file   *replhook.LeaseFile
	events *notifier
	// lost runs once when the lease is lost for good, with no lock held.
	lost func(error)
	// freeze, set by tests, keeps the renewals from going while it holds
	// a value.
	freeze chan struct{}
	// renewing holds one renewal at a time: two at once would both write
	// over the same ETag, and the one that came second would take the 412
	// for a loss.
	renewing sync.Mutex

	mu   sync.Mutex
	etag string // of the record this process wrote last
	body []byte // that record
	gen  int64
	sent int64 // Clock as the last renewal that went through was sent
	// tried is the Clock of the first try of a renewal since the last one
	// that went through, 0 for none.
	tried int64
	held  bool
	// fenced says Start took the next TXID of the replica (the token): from
	// then on the lease file lets writes go until the deadline.
	fenced bool
	// gone is why the lease is lost for good, nil while it is not.
	gone     error
	refusing bool // EventLeaseLost went and no renewal since
	// While Start waits: the holder, its generation, and the Clock when
	// this machine last saw its ETag change.
	waiting   bool
	holder    string
	holderGen int64
	seen      int64

	ended bool // end ran

	stop chan struct{} // closed to stop the renewals
	done chan struct{} // closed once they stopped
}

// newLease is the lease of the replica at path in the bucket for the
// database db, whose lease file is file.
func newLease(client *s3.Client, path, url, db string, file *replhook.LeaseFile, t leaseTiming, events *notifier) *lease {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	// A nonce of its own for each taking: two processes of one host name
	// and pid, as containers have, or two takings in one process, are
	// never taken for one owner, which put would take for its own write.
	var nonce [4]byte
	rand.Read(nonce[:])
	return &lease{client: client, key: path + "/" + leaseName, url: url, db: db, owner: fmt.Sprintf("%s:%d:%s", host, os.Getpid(), hex.EncodeToString(nonce[:])),
		t: t, file: file, events: events}
}

// errNotLeased is the error of work on the replica that waits for the lease
// to be renewed: deletes, compactions and snapshots, past the deadline.
var errNotLeased = errors.New("replica: the lease is not renewed: deletes, compactions and snapshots wait")

// record is the record of generation gen this process writes now, as JSON.
func (l *lease) record(gen int64) []byte {
	b, _ := json.Marshal(leaseRecord{Generation: gen, ExpiresAt: time.Now().Add(l.t.ttl).UTC(), Owner: l.owner})
	return b
}

// put writes body, the record of generation gen, over the record of etag
// (a new one for ""), and gives the new ETag. A 412 that finds the record
// of this process at gen there is a write of this process whose answer was
// lost, at this try or an earlier one: it went through, and earlier says
// so. Another machine that takes the lease writes a later generation.
func (l *lease) put(ctx context.Context, body []byte, etag string, gen int64) (got string, earlier bool, err error) {
	opt := s3.PutOptions{IfMatch: etag, IfNoneMatch: etag == ""}
	got, err = l.client.PutETag(ctx, l.key, bytes.NewReader(body), int64(len(body)), opt)
	if err == nil && got == "" {
		// No ETag, no condition on the next write.
		return "", false, errors.New("replica: the store answered the write of the lease with no ETag")
	}
	if errors.Is(err, s3.ErrPreconditionFailed) {
		now, info, rerr := l.client.ReadSmall(ctx, l.key, 1<<16)
		if rerr != nil {
			// The 412 may be of this process's own write: not known to be
			// lost.
			return "", false, fmt.Errorf("replica: the write of the lease of %s was refused, and reading it to see whose it is failed: %w", l.url, rerr)
		}
		var rec leaseRecord
		if json.Unmarshal(now, &rec) == nil && rec.Owner == l.owner && rec.Generation == gen && info.ETag != "" {
			return info.ETag, true, nil
		}
	}
	return got, false, err
}

// take writes the record of generation gen over etag ("" for none): ok
// false when another machine was first.
func (l *lease) take(ctx context.Context, etag string, gen int64) (ok bool, err error) {
	body := l.record(gen)
	sent := replhook.Clock()
	got, _, err := l.put(ctx, body, etag, gen)
	if errors.Is(err, s3.ErrPreconditionFailed) || errors.Is(err, s3.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	l.mu.Lock()
	l.etag, l.body, l.gen, l.sent, l.held, l.waiting = got, body, gen, sent, true, false
	l.mu.Unlock()
	// No writes yet: Start has not taken the next TXID (fence).
	l.file.Set(0, gen, sent, false)
	return true, nil
}

// acquire takes the lease, waiting while another machine holds it, until
// ctx ends: then the error is a *LeaseHeldError. waits runs as it starts to
// wait. It fails at once when the store cannot be reached as it starts.
// The renewals run from then on, until release or the loss.
func (l *lease) acquire(ctx context.Context, waits func()) error {
	var etag string // of the record seen last
	var lastErr error
	told := false
	var tellAt time.Time
	for {
		body, info, err := l.client.ReadSmall(ctx, l.key, 1<<16)
		switch {
		case errors.Is(err, s3.ErrNotFound):
			ok, err := l.take(ctx, "", 1)
			if err != nil {
				return err
			}
			if ok {
				l.taken(fmt.Sprintf("took the lease of %s (generation 1), which no one held", l.url))
				return nil
			}
			continue
		case err != nil && !told:
			return err
		case err != nil:
			lastErr = err
		default:
			var rec leaseRecord
			if json.Unmarshal(body, &rec) != nil {
				// Not a record this package or Litestream reads: taken over
				// like one not renewed.
				rec = leaseRecord{Generation: 0, Owner: "an unknown owner", ExpiresAt: time.Now()}
			}
			if rec.released() {
				ok, err := l.take(ctx, info.ETag, rec.Generation+1)
				if err != nil {
					return err
				}
				if ok {
					l.taken(fmt.Sprintf("took the lease of %s (generation %d), which was released", l.url, rec.Generation+1))
					return nil
				}
				continue
			}
			l.mu.Lock()
			if info.ETag != etag {
				etag, l.seen = info.ETag, replhook.Clock()
			}
			l.waiting, l.holder, l.holderGen = true, rec.Owner, rec.Generation
			l.mu.Unlock()
			if !told {
				told = true
				waits()
			}
		}
		// Wait: a HEAD every poll, until the ETag changes or stays for ttl.
		for {
			if now := time.Now(); !now.Before(tellAt) {
				tellAt = now.Add(l.t.tell)
				l.events.add(Event{Kind: EventLeaseWait, Lease: l.status()})
			}
			t := time.NewTimer(l.t.poll)
			select {
			case <-ctx.Done():
				t.Stop()
				l.mu.Lock()
				e := &LeaseHeldError{URL: l.url, Owner: l.holder, Generation: l.holderGen, Renewed: time.Duration(replhook.Clock() - l.seen)}
				l.mu.Unlock()
				if lastErr != nil {
					return fmt.Errorf("%w (and the store answered: %v)", e, lastErr)
				}
				return e
			case <-t.C:
			}
			h, err := l.client.Head(ctx, l.key)
			if errors.Is(err, s3.ErrNotFound) {
				break
			} else if err != nil {
				lastErr = err
				continue
			}
			lastErr = nil
			if h.ETag != etag {
				break // read it again: renewed, released or taken
			}
			l.mu.Lock()
			silent := time.Duration(replhook.Clock() - l.seen)
			holder, gen := l.holder, l.holderGen
			l.mu.Unlock()
			if silent < l.t.ttl {
				continue
			}
			ok, err := l.take(ctx, etag, gen+1)
			if err != nil {
				lastErr = err
				continue
			}
			if ok {
				l.taken(fmt.Sprintf("took the lease of %s (generation %d) after %s did not renew it for %s", l.url, gen+1, holder, silent.Round(time.Second)))
				return nil
			}
			break // another machine was first, or the holder renewed
		}
	}
}

// taken starts the renewals of a lease just taken, and tells OnEvent.
func (l *lease) taken(why string) {
	stop, done := make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	l.stop, l.done = stop, done
	l.mu.Unlock()
	go l.renewals(stop, done)
	l.events.add(Event{Kind: EventLeaseTaken, Lease: l.status(), Err: errors.New("replica: " + why)})
}

// fence lets writes go under the lease: Start took the next TXID of the
// replica. It fails when the lease was lost meanwhile: writes stay
// refused, and Start must not say ready.
func (l *lease) fence() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone != nil {
		return l.gone
	}
	l.fenced = true
	l.file.Set(l.deadline(l.sent), l.gen, l.sent, false)
	return nil
}

// deadline is when writes stop after a renewal sent at sent.
func (l *lease) deadline(sent int64) int64 { return sent + int64(l.t.ttl-l.t.margin) }

// live says the deadline is ahead: deletes, compactions and snapshots may
// go.
func (l *lease) live() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held && l.gone == nil && replhook.Clock() < l.deadline(l.sent)
}

// renewals renews the lease every renew, and every poll after a failure,
// until stop or the loss.
func (l *lease) renewals(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	wait := l.t.renew
	for {
		t := time.NewTimer(wait)
		select {
		case <-stop:
			t.Stop()
			return
		case <-t.C:
		}
		if l.freeze != nil {
			select {
			case l.freeze <- struct{}{}:
				<-l.freeze
			case <-stop:
				return
			}
		}
		switch err := l.renew(context.Background(), stop); {
		case err == nil:
			wait = l.t.renew
		case errors.Is(err, errLeaseGone):
			return
		default:
			wait = l.t.poll
		}
	}
}

// errLeaseGone is the error of renew once the lease is lost for good.
var errLeaseGone = errors.New("replica: the lease is lost")

// renew renews the lease once, until stop or parent ends. It tells OnEvent when writes
// stop for want of a renewal, and when they go on again.
func (l *lease) renew(parent context.Context, stop <-chan struct{}) error {
	l.renewing.Lock()
	defer l.renewing.Unlock()
	l.mu.Lock()
	etag, gen := l.etag, l.gen
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, l.t.ttl)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	body := l.record(gen)
	sent := replhook.Clock()
	l.mu.Lock()
	if l.tried == 0 {
		l.tried = sent
	}
	first := l.tried
	l.mu.Unlock()
	got, earlier, err := l.put(ctx, body, etag, gen)
	if earlier {
		// The write that went through may be one of an earlier try: its
		// time is the first since the last renewal, which ends writes
		// sooner.
		sent = first
	}
	if errors.Is(err, s3.ErrPreconditionFailed) || errors.Is(err, s3.ErrNotFound) {
		l.lose(fmt.Errorf("%w: another machine took the lease of %s", ErrConflict, l.url), false)
		return errLeaseGone
	}
	l.mu.Lock()
	if l.gone != nil {
		l.mu.Unlock()
		return errLeaseGone
	}
	if err != nil {
		send := !l.refusing && l.fenced && replhook.Clock() >= l.deadline(l.sent)
		if send {
			l.refusing = true
		}
		l.mu.Unlock()
		if send {
			l.events.add(Event{Kind: EventLeaseLost, Lease: l.status(), Err: fmt.Errorf("replica: writes to %s are refused: the lease of %s could not be renewed: %w", l.db, l.url, err)})
		}
		return err
	}
	l.etag, l.body, l.sent, l.tried = got, body, sent, 0
	if l.fenced {
		l.file.Set(l.deadline(sent), gen, sent, false)
	}
	was := l.refusing
	l.refusing = false
	l.mu.Unlock()
	if was {
		l.events.add(Event{Kind: EventLeaseRenewed, Lease: l.status()})
	}
	return nil
}

// lose loses the lease for good, with err: writes are refused from now on,
// and the work on the replica stops (lost). Unless another machine took it
// (taken), it is let go, so that another machine can take over.
func (l *lease) lose(err error, release bool) {
	l.mu.Lock()
	if l.gone != nil {
		l.mu.Unlock()
		return
	}
	l.gone = err
	l.file.Set(0, l.gen, l.sent, true)
	etag, gen, held := l.etag, l.gen, l.held
	l.held = false
	l.mu.Unlock()
	if release && held && etag != "" {
		ctx, cancel := context.WithTimeout(context.Background(), l.t.ttl)
		l.release(ctx, etag, gen)
		cancel()
	}
	l.events.add(Event{Kind: EventLeaseLost, Lease: l.status(), Err: err})
	if l.lost != nil {
		l.lost(err)
	}
}

// releasedRecord is the record of a lease of generation gen let go.
func releasedRecord(gen int64) []byte {
	b, _ := json.Marshal(leaseRecord{Generation: gen, ExpiresAt: time.Unix(0, 0).UTC()})
	return b
}

// end stops the renewals and refuses writes, and lets the lease go when
// release: what was written is uploaded. It runs as replication ends.
func (l *lease) end(ctx context.Context, release bool) error {
	// The renewals stop first: one under way would write a deadline
	// again, and move the ETag the release writes over.
	l.mu.Lock()
	stop, done := l.stop, l.done
	l.stop = nil
	l.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	l.mu.Lock()
	held := l.held && l.gone == nil
	l.held, l.fenced = false, false
	etag, gen, sent := l.etag, l.gen, l.sent
	if l.gone == nil {
		l.file.Set(0, gen, sent, false)
	}
	release = release && !l.ended
	if !l.ended {
		l.ended = true
		// The reference of OpenLease. The driver keeps its own while the
		// database is open, so that its writes stay refused.
		defer l.file.Release()
	}
	l.mu.Unlock()
	if !release || !held || etag == "" {
		return nil
	}
	if err := l.release(ctx, etag, gen); err != nil {
		return fmt.Errorf("replica: releasing the lease of %s (it ends by itself %s after its last renewal): %w", l.url, l.t.ttl, err)
	}
	return nil
}

// refuse stops writes now, as replication ends: the last staging comes
// after it, so that nothing written is left out of the replica.
func (l *lease) refuse() {
	l.mu.Lock()
	defer l.mu.Unlock()
	// A renewal from now on writes no deadline.
	l.fenced = false
	if l.gone == nil {
		l.file.Set(0, l.gen, l.sent, false)
	}
}

// status is how the lease stands, for State.Lease and the events.
func (l *lease) status() *LeaseStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := replhook.Clock()
	s := &LeaseStatus{Refusing: l.file.Refused() != nil}
	switch {
	case l.waiting:
		s.Holder, s.Generation, s.Renewed = l.holder, l.holderGen, time.Duration(now-l.seen)
	case l.sent > 0:
		s.Holder, s.Generation, s.Renewed = l.owner, l.gen, time.Duration(now-l.sent)
	}
	return s
}

// probeIfMatch checks that the store writes over a key only with its
// ETag (If-Match), which the lease needs.
func probeIfMatch(ctx context.Context, c *s3.Client, path string) error {
	var id [8]byte
	rand.Read(id[:])
	key := fmt.Sprintf("%s/probe/%s-ifmatch", path, hex.EncodeToString(id[:]))
	unsupported := func(what string) error {
		return fmt.Errorf("%w: the store %s (If-Match). Lease needs it: leave out Lease, or use a store that supports it (AWS S3, R2, MinIO)",
			ErrNoConditionalWrites, what)
	}
	first := []byte("probe")
	etag, err := c.PutETag(ctx, key, bytes.NewReader(first), int64(len(first)), s3.PutOptions{IfNoneMatch: true})
	if errors.Is(err, s3.ErrPreconditionFailed) {
		// The answer to the first try was lost.
		var info s3.Info
		_, info, err = c.ReadSmall(ctx, key, 1<<10)
		etag = info.ETag
	}
	if err != nil {
		return err
	}
	// Within ctx: a probe object left behind is removed with the others
	// after a while (dropProbes).
	defer c.Delete(ctx, key)
	if etag == "" {
		// A write with no ETag to give If-Match would have no condition.
		return unsupported("answers a PUT with no ETag, which a write over an object with its ETag needs")
	}
	other := `"0123456789abcdef0123456789abcdef"`
	if etag == other {
		other = `"fedcba9876543210fedcba9876543210"`
	}
	second := []byte("probe-other")
	_, err = c.PutETag(ctx, key, bytes.NewReader(second), int64(len(second)), s3.PutOptions{IfMatch: other})
	switch {
	case err == nil:
		return unsupported("wrote over an object whose ETag was not the one given")
	case !errors.Is(err, s3.ErrPreconditionFailed):
		return err
	}
	third := []byte("probe-ours")
	got, err := c.PutETag(ctx, key, bytes.NewReader(third), int64(len(third)), s3.PutOptions{IfMatch: etag})
	if errors.Is(err, s3.ErrPreconditionFailed) {
		now, info, rerr := c.ReadSmall(ctx, key, 1<<10)
		if rerr != nil {
			return rerr
		}
		if !bytes.Equal(now, third) {
			return unsupported("refused to write over an object with its own ETag")
		}
		got, err = info.ETag, nil // the answer to the first try was lost
	}
	if err == nil && got == "" {
		return unsupported("answers a PUT with no ETag, which a write over an object with its ETag needs")
	}
	return err
}

// isWaiting says acquire waits for another machine's lease.
func (l *lease) isWaiting() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.waiting
}

// followedLease is how the lease of the database db stands, read in its
// lease file, for a process that follows the holder of the lock of its
// staging, whose state file is st: nil when the holder takes no lease.
func followedLease(db string, st stateFile, ready bool) *LeaseStatus {
	f, ok, err := replhook.OpenLease(db, false)
	if err != nil || !ok {
		return nil
	}
	defer f.Release()
	deadline, gen, renewed, _ := f.Read()
	if deadline == math.MaxInt64 {
		return nil
	}
	s := &LeaseStatus{Generation: gen, Refusing: f.Refused() != nil}
	if renewed > 0 {
		s.Renewed = time.Duration(replhook.Clock() - renewed)
	}
	if ready {
		host, _ := os.Hostname()
		s.Holder = fmt.Sprintf("%s:%d", host, st.PID)
	}
	return s
}

// release writes the released record of generation gen over the record of
// etag. A renewal stopped as it waited for its answer may have gone
// through and moved the ETag: a record of this process at gen is still its
// own, and is released at its ETag. Another's is left as it is.
func (l *lease) release(ctx context.Context, etag string, gen int64) error {
	body := releasedRecord(gen)
	err := l.client.Put(ctx, l.key, bytes.NewReader(body), int64(len(body)), s3.PutOptions{IfMatch: etag})
	if !errors.Is(err, s3.ErrPreconditionFailed) {
		return err
	}
	now, info, err := l.client.ReadSmall(ctx, l.key, 1<<16)
	if err != nil {
		return err
	}
	var rec leaseRecord
	if json.Unmarshal(now, &rec) != nil || rec.Owner != l.owner || rec.Generation != gen || info.ETag == "" {
		return nil
	}
	err = l.client.Put(ctx, l.key, bytes.NewReader(body), int64(len(body)), s3.PutOptions{IfMatch: info.ETag})
	if errors.Is(err, s3.ErrPreconditionFailed) {
		err = nil // taken meanwhile
	}
	return err
}
