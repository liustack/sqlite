// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/replica/internal/s3"
)

// testLeaseTiming is the lease of the tests: 30 seconds on the clock of the
// lease, which the tests move on (skew) rather than wait, renewed and
// looked at often in real time.
var testLeaseTiming = leaseTiming{ttl: 30 * time.Second, renew: 100 * time.Millisecond, margin: 5 * time.Second,
	poll: 20 * time.Millisecond, tell: 200 * time.Millisecond}

// skew moves the clock of the lease on by d, for the rest of the test.
func skew(t *testing.T, d time.Duration) {
	t.Helper()
	replhook.SetClockSkew(d)
	t.Cleanup(func() { replhook.SetClockSkew(0) })
}

// onMachine is the database app.db of a machine of its own, with a table
// t made before replication.
func onMachine(t *testing.T) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name)
	return name
}

// leaseConfig is a config with a lease, uploads in the background.
func leaseConfig(t *testing.T) config {
	cfg := multiConfig(t)
	cfg.lease = true
	return cfg
}

// frozen is an option that keeps the renewals of the lease from going
// until the value of the channel it gives is taken.
func frozen() (Option, chan struct{}) {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return func(o *options) { o.leaseFreeze = ch }, ch
}

// waitPhase waits up to 10s for Status of db to say phase, and returns it.
func waitPhase(t *testing.T, db *sql.DB, phase Phase) State {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s, err := Status(db)
		if err == nil && s.Phase == phase {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("Status: %v, %v, want phase %v", s.Phase, err, phase)
		}
	}
}

// startAsync starts replicating db in a goroutine, and gives Start's error
// on the channel.
func startAsync(ctx context.Context, db *sql.DB, cfg config, opts ...Option) chan error {
	errc := make(chan error, 1)
	go func() {
		_, err := start(ctx, db, cfg.store(), append(cfg.options(), opts...))
		errc <- err
	}()
	return errc
}

// lockRecord is lock.json of the replica of cfg, and its ETag.
func lockRecord(t *testing.T, cfg config) (leaseRecord, string) {
	t.Helper()
	c, path := client(t, cfg)
	body, info, err := c.ReadSmall(context.Background(), path+"/"+leaseName, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	var rec leaseRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatal(err)
	}
	return rec, info.ETag
}

func wantRefused(t *testing.T, what string, err error) *LeaseLostError {
	t.Helper()
	var e *LeaseLostError
	if !errors.Is(err, ErrLeaseLost) || !errors.As(err, &e) {
		t.Fatalf("%s: %v, want a *LeaseLostError", what, err)
	}
	return e
}

func rows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// While machine A holds the lease and renews it, the Start of machine B
// waits: Status says so and who holds it, OnEvent hears of it every 30s
// (200ms here), and when its context ends Start fails with a
// *LeaseHeldError under ErrConflict. Nothing is printed or logged.
func TestLeaseWaitWhileHeld(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	var printed bytes.Buffer
	read := make(chan struct{})
	go func() {
		io.Copy(&printed, r)
		close(read)
	}()
	var logged atomic.Int64
	was := slog.Default()
	slog.SetDefault(slog.New(countHandler{&logged}))
	defer func() {
		slog.SetDefault(was)
		os.Stderr = stderr
	}()

	cfg := leaseConfig(t)
	cfg.OnError = nil
	a := openApp(t, onMachine(t))
	ra := startOn(t, a, cfg)
	b := openApp(t, onMachine(t))
	var got events
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	began := time.Now()
	errc := startAsync(ctx, b, cfg, OnEvent(got.add))
	s := waitPhase(t, b, PhaseWaitingLease)
	if s.Lease == nil || s.Lease.Holder != ra.lease.owner || s.Lease.Generation != 1 || s.Lease.Renewed > 10*time.Second {
		t.Fatalf("Status of the machine that waits: %+v, want %s, generation 1, renewed within 10s", s.Lease, ra.lease.owner)
	}
	err = <-errc
	if took := time.Since(began); took < 1400*time.Millisecond {
		t.Fatalf("Start returned after %v, before its context ended", took)
	}
	var held *LeaseHeldError
	if !errors.As(err, &held) || !errors.Is(err, ErrConflict) || held.Owner != ra.lease.owner || held.URL != cfg.URL {
		t.Fatalf("Start: %v, want a *LeaseHeldError under ErrConflict", err)
	}
	waits := 0
	for _, k := range got.kinds() {
		if k == EventLeaseWait {
			waits++
		}
	}
	if waits < 3 {
		t.Errorf("%d EventLeaseWait in 1.5s, want one at the start and one each 200ms", waits)
	}
	if _, err := Status(b); err == nil {
		t.Error("Status of a database whose Start failed: no error")
	}
	w.Close()
	<-read
	if printed.Len() > 0 || logged.Load() > 0 {
		t.Errorf("printed %q, logged %d records", printed.String(), logged.Load())
	}
}

// A machine that closes lets the lease go once it uploaded its last
// write: the machine that waits takes over at once, restores that write,
// and takes the next TXID before Start returns.
func TestLeaseHandover(t *testing.T) {
	cfg := leaseConfig(t)
	a := openApp(t, onMachine(t))
	ra := startOn(t, a, cfg)
	run(t, a, "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)")
	b := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	errc := startAsync(context.Background(), b, cfg)
	waitPhase(t, b, PhaseWaitingLease)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	end := ra.Status().Latest.TXID
	closed := time.Now()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(closed); took > 2*time.Second {
		t.Errorf("took over %v after the release", took)
	}
	if n := rows(t, b); n != 2 {
		t.Fatalf("%d rows restored, want 2", n)
	}
	rb := replicatorOf(t, b)
	if got := rb.Status().Latest.TXID; got != end+1 {
		t.Errorf("the replica ends at TXID %d after the takeover, want %d (the token)", got, end+1)
	}
	if rec, _ := lockRecord(t, cfg); rec.Generation != 2 || rec.Owner != rb.lease.owner {
		t.Errorf("lock.json: %+v, want generation 2 of %s", rec, rb.lease.owner)
	}
	run(t, b, "INSERT INTO t VALUES (3)")
	syncNow(t, &testReplica{rb, b})
	if n := count(t, cfg, "t"); n != 3 {
		t.Errorf("%d rows in the replica, want 3", n)
	}
}

// A machine that stops renewing without letting the lease go, as one that
// was killed, loses it once its ETag stayed the same for 30 seconds on the
// clock of the machine that waits, and not before.
func TestLeaseTakeoverAfterSilence(t *testing.T) {
	cfg := leaseConfig(t)
	a := openApp(t, onMachine(t))
	freeze, _ := frozen()
	startOn(t, a, cfg, freeze)
	b := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	errc := startAsync(context.Background(), b, cfg)
	waitPhase(t, b, PhaseWaitingLease)
	skew(t, 29*time.Second)
	time.Sleep(20 * testLeaseTiming.poll)
	select {
	case err := <-errc:
		t.Fatalf("took over 29s after the last renewal: %v", err)
	default:
	}
	skew(t, 31*time.Second)
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not take over 31s after the last renewal")
	}
	if rec, _ := lockRecord(t, cfg); rec.Generation != 2 {
		t.Errorf("lock.json: %+v, want generation 2", rec)
	}
}

// A holder frozen past the end of its lease, whose writes are already
// refused, wakes up after another machine took over and took the next
// TXID: its upload of that TXID is refused, it stops all its work on the
// replica, and its writes stay refused. The replica has only the history
// of the new machine.
func TestLeaseFencedOldHolder(t *testing.T) {
	cfg := testConfig(t)
	cfg.lease, cfg.manual = true, true
	a := openApp(t, onMachine(t))
	freeze, thaw := frozen()
	ra := startOn(t, a, cfg, freeze)
	run(t, a, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{ra, a})
	end := ra.Status().Latest.TXID
	run(t, a, "INSERT INTO t VALUES (2)")
	if err := ra.c.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	skew(t, 31*time.Second)
	_, err := a.Exec("INSERT INTO t VALUES (3)")
	wantRefused(t, "a write of the frozen holder past its deadline", err)

	b := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	rb := startAfterSilence(t, b, cfg)
	if got := rb.Status().Latest.TXID; got != end+1 {
		t.Fatalf("the new holder's token: the replica ends at %d, want %d", got, end+1)
	}
	<-thaw
	if err := ra.Sync(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("the upload of the woken holder: %v, want ErrConflict", err)
	}
	_, err = a.Exec("INSERT INTO t VALUES (4)")
	if e := wantRefused(t, "a write of the old holder", err); !e.Taken {
		t.Errorf("%v: want Taken", err)
	}
	if s, err := Status(a); err != nil || s.Phase != PhaseStopped || !errors.Is(s.Err, ErrConflict) || s.Lease == nil || !s.Lease.Refusing {
		t.Errorf("Status of the old holder: %v, %v, %v, %+v", s.Phase, s.Err, err, s.Lease)
	}
	if n := count(t, cfg, "t"); n != 1 {
		t.Fatalf("%d rows in the replica, want 1: the old holder's second write must not be there", n)
	}
	run(t, b, "INSERT INTO t VALUES (5)")
	syncNow(t, &testReplica{rb, b})
	name := filepath.Join(t.TempDir(), "check.db")
	if _, err := restore(context.Background(), name, cfg, restoreAt{}); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, name); !strings.Contains(got, "5") || strings.Contains(got, "2") {
		t.Errorf("the replica holds %s, want rows 1 and 5", got)
	}
}

// The old holder uploads the next TXID just before the new one takes it:
// the new holder reads the replica's end again, copies it over its
// database, which holds nothing of its own, and takes the TXID after.
func TestLeaseTokenRace(t *testing.T) {
	cfg := testConfig(t)
	cfg.lease, cfg.manual = true, true
	a := openApp(t, onMachine(t))
	freeze, _ := frozen()
	ra := startOn(t, a, cfg, freeze)
	run(t, a, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{ra, a})
	end := ra.Status().Latest.TXID
	run(t, a, "INSERT INTO t VALUES (2)")
	if err := ra.c.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	skew(t, 31*time.Second)
	b := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	var once sync.Once
	rb := startAfterSilence(t, b, cfg, func(o *options) {
		o.fenceHook = func() {
			once.Do(func() {
				if err := ra.Sync(context.Background()); err != nil {
					t.Errorf("the old holder's upload: %v", err)
				}
			})
		}
	})
	if n := rows(t, b); n != 2 {
		t.Fatalf("%d rows in the new holder's database, want 2, with the old holder's last", n)
	}
	if got := rb.Status().Latest.TXID; got != end+2 {
		t.Fatalf("the replica ends at %d, want %d", got, end+2)
	}
	run(t, b, "INSERT INTO t VALUES (3)")
	syncNow(t, &testReplica{rb, b})
	if n := count(t, cfg, "t"); n != 3 {
		t.Fatalf("%d rows in the replica, want 3", n)
	}
}

// A Start that brings the database to the replica's new end (a catch up)
// still reports to sqlite.Stats once ready, and what sqlite.Stats reads
// meanwhile is never torn (go test -race).
func TestLeaseCatchUpStats(t *testing.T) {
	cfg := testConfig(t)
	cfg.lease, cfg.manual = true, true
	a := openApp(t, onMachine(t))
	freeze, _ := frozen()
	ra := startOn(t, a, cfg, freeze)
	run(t, a, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{ra, a})
	run(t, a, "INSERT INTO t VALUES (2)")
	if err := ra.c.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	skew(t, 31*time.Second)
	name := filepath.Join(t.TempDir(), "app.db")
	b := openApp(t, name)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				sqlite.Stats()
			}
		}
	})
	var once sync.Once
	startAfterSilence(t, b, cfg, func(o *options) {
		o.fenceHook = func() {
			once.Do(func() {
				if err := ra.Sync(context.Background()); err != nil {
					t.Errorf("the old holder's upload: %v", err)
				}
			})
		}
	})
	close(stop)
	wg.Wait()
	if n := rows(t, b); n != 2 {
		t.Fatalf("%d rows, want 2: no catch up", n)
	}
	if f := reported(t, name); f == nil || f.Replica == nil {
		t.Fatalf("sqlite.Stats after a catch up: %+v, want the replica", f)
	}
}

// A machine that starts again with staged writes not uploaded, whose next
// TXID another machine takes first, fails with ErrDiverged: its database
// and staged files are not written over.
func TestLeaseTokenDiverged(t *testing.T) {
	cfg, cnt := countingStore(t, testConfig(t))
	cfg.lease, cfg.manual = true, true
	name := onMachine(t)
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{r, db})
	end := r.Status().Latest.TXID
	run(t, db, "INSERT INTO t VALUES (2)")
	if err := r.c.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Closed while the store is down: the write stays staged, and the lease
	// is not let go.
	cnt.down.Store(1)
	if err := db.Close(); err == nil {
		t.Fatal("Close with the store down: no error")
	}
	cnt.down.Store(0)
	c, path := client(t, cfg)
	db = openApp(t, name)
	errc := startAsync(context.Background(), db, cfg, func(o *options) {
		o.fenceHook = func() {
			// Another machine's file as the next TXID.
			other := []byte("another machine's file")
			key := levelKey(path, 0, ltx.TXID(end+1), ltx.TXID(end+1))
			if err := c.Put(context.Background(), key, bytes.NewReader(other), int64(len(other)), s3.PutOptions{IfNoneMatch: true}); err != nil {
				t.Errorf("putting the other file: %v", err)
			}
		}
	})
	// The lease of the machine before was not let go.
	waitPhase(t, db, PhaseWaitingLease)
	skew(t, 31*time.Second)
	if err := <-errc; !errors.Is(err, ErrDiverged) {
		t.Fatalf("Start: %v, want ErrDiverged", err)
	}
	if n := rows(t, db); n != 2 {
		t.Fatalf("%d rows, want 2: the database was written over", n)
	}
	staged, err := os.ReadDir(filepath.Join(name+"-replica", "ltx", "0"))
	if err != nil || !stagedHas(staged, end+1) {
		t.Fatalf("the staged write is gone: %v", err)
	}
}

// While the lease cannot be renewed, writes go on until 25 seconds after
// the last renewal that went through was sent, and are refused from then
// on, reads not. Once a renewal goes through, writes go on.
func TestLeaseRenewFailRefusesWrites(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	var got events
	db := openApp(t, onMachine(t))
	startOn(t, db, cfg, OnEvent(got.add))
	run(t, db, "INSERT INTO t VALUES (1)")
	cnt.down.Store(1)
	time.Sleep(3 * testLeaseTiming.renew)
	skew(t, 24*time.Second)
	run(t, db, "INSERT INTO t VALUES (2)")
	skew(t, 26*time.Second)
	_, err := db.Exec("INSERT INTO t VALUES (3)")
	if e := wantRefused(t, "a write 26s after the last renewal", err); e.Taken || e.Since < 25*time.Second {
		t.Errorf("%+v: want Since past 25s, not Taken", e)
	}
	if n := rows(t, db); n != 2 {
		t.Fatalf("%d rows read, want 2", n)
	}
	if s, err := Status(db); err != nil || s.Lease == nil || !s.Lease.Refusing {
		t.Fatalf("Status: %+v, %v, want Refusing", s.Lease, err)
	}
	got.wait(t, EventLeaseLost)
	cnt.down.Store(0)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := db.Exec("INSERT INTO t VALUES (4)"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("writes still refused once the store is back: %v", err)
		}
	}
	got.wait(t, EventLeaseRenewed)
}

// A transaction that began before the end of the lease and commits after
// it is refused at its commit: nothing of it is in the database.
func TestLeaseRefuseAtCommit(t *testing.T) {
	cfg := leaseConfig(t)
	db := openApp(t, onMachine(t))
	freeze, _ := frozen()
	startOn(t, db, cfg, freeze)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	skew(t, 26*time.Second)
	wantRefused(t, "the commit", tx.Commit())
	if n := rows(t, db); n != 0 {
		t.Fatalf("%d rows, want 0", n)
	}
}

// A batch of group commit that commits after the end of the lease is
// refused whole: each statement gets ErrLeaseLost, and none stays.
func TestLeaseBatchRefused(t *testing.T) {
	ctx := context.Background()
	cfg := leaseConfig(t)
	name := onMachine(t)
	db := openApp(t, name)
	freeze, _ := frozen()
	startOn(t, db, cfg, freeze)
	hold, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if _, err := hold.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = db.Exec("INSERT INTO t VALUES (?)", i) })
	}
	waitLockWaits(t, name, n)
	skew(t, 26*time.Second)
	_, err = hold.ExecContext(ctx, "COMMIT")
	wantRefused(t, "the commit of the holder of the write lock", err)
	wg.Wait()
	for _, err := range errs {
		wantRefused(t, "a statement of the batch", err)
	}
	if got := rows(t, db); got != 0 {
		t.Fatalf("%d rows, want 0", got)
	}
}

// A renewal answered 412 means another machine took the lease: writes are
// refused at once and for good, also once the store answers again, and
// Status.Err is under ErrConflict.
func TestLeaseLost412Permanent(t *testing.T) {
	cfg := leaseConfig(t)
	var got events
	db := openApp(t, onMachine(t))
	startOn(t, db, cfg, OnEvent(got.add))
	run(t, db, "INSERT INTO t VALUES (1)")
	c, path := client(t, cfg)
	other, _ := json.Marshal(leaseRecord{Generation: 9, ExpiresAt: time.Now().Add(time.Minute), Owner: "other:1"})
	if err := c.Put(context.Background(), path+"/"+leaseName, bytes.NewReader(other), int64(len(other)), s3.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	got.wait(t, EventLeaseLost)
	_, err := db.Exec("INSERT INTO t VALUES (2)")
	if e := wantRefused(t, "a write after the lease was taken", err); !e.Taken {
		t.Errorf("%v: want Taken", err)
	}
	s, err := Status(db)
	if err != nil || !errors.Is(s.Err, ErrConflict) || s.Phase != PhaseStopped {
		t.Fatalf("Status: %v, %v, %v", s.Phase, s.Err, err)
	}
	time.Sleep(10 * testLeaseTiming.renew)
	_, err = db.Exec("INSERT INTO t VALUES (3)")
	wantRefused(t, "a write later", err)
	if rec, _ := lockRecord(t, cfg); rec.Owner != "other:1" {
		t.Errorf("lock.json was written over: %+v", rec)
	}
}

// With the store down as it starts, Start under a lease fails, as without
// one.
func TestLeaseStoreDownAtStart(t *testing.T) {
	cfg := leaseConfig(t)
	cfg.URL = withEndpoint(t, cfg.URL, "http://127.0.0.1:1")
	db := openApp(t, onMachine(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := start(ctx, db, cfg.store(), cfg.options()); err == nil {
		t.Fatal("Start with the store down: no error")
	} else if ctx.Err() != nil {
		t.Fatalf("Start ended with its context: %v", err)
	}
}

// Two machines that start at once: one takes the lease and replicates, the
// other waits, says for whom in Status, does not return from Start and
// uploads nothing, until its context ends.
func TestLeaseTwoDeploys(t *testing.T) {
	cfg := leaseConfig(t)
	a, b := openApp(t, onMachine(t)), openApp(t, onMachine(t))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ea, eb := startAsync(ctx, a, cfg), startAsync(ctx, b, cfg)
	var won, lost *sql.DB
	var lostErr chan error
	select {
	case err := <-ea:
		if err != nil {
			t.Fatal(err)
		}
		won, lost, lostErr = a, b, eb
	case err := <-eb:
		if err != nil {
			t.Fatal(err)
		}
		won, lost, lostErr = b, a, ea
	}
	rw := replicatorOf(t, won)
	s := waitPhase(t, lost, PhaseWaitingLease)
	if s.Lease == nil || s.Lease.Holder != rw.lease.owner {
		t.Fatalf("Status of the one that waits: %+v", s.Lease)
	}
	run(t, won, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{rw, won})
	end := rw.Status().Latest.TXID
	var held *LeaseHeldError
	if err := <-lostErr; !errors.As(err, &held) {
		t.Fatalf("Start of the one that waited: %v, want a *LeaseHeldError", err)
	}
	c, path := client(t, cfg)
	files, err := listRemote(context.Background(), c, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if uint64(f.max) > end {
			t.Errorf("a file past the holder's end: %s", f.key)
		}
	}
}

// The lease refuses the writes of the process that holds it alone: once
// it could not renew for 25 seconds, the holder's own writes fail, and
// those of a process that follows it go on, into the WAL the holder
// uploads. Once the holder is killed, the follower takes the lock of the
// staging and waits for the lease the holder left, and once it holds it,
// it uploads every write of both.
func TestLeaseFollowerTakesOver(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	name := onMachine(t)
	a := startProc(t, cfg)
	a.must("open " + name)
	a.must("start-lease " + cfg.URL)
	c := startProc(t, cfg)
	c.must("open " + name)
	c.must("start-lease " + cfg.URL)
	c.must("exec INSERT INTO t VALUES (1)")
	cnt.down.Store(1)
	time.Sleep(3 * testLeaseTiming.renew)
	a.must("skew 26s")
	c.must("skew 26s")
	if _, err := a.do("exec INSERT INTO t VALUES (2)"); err == nil || !strings.Contains(err.Error(), ErrLeaseLost.Error()) {
		t.Fatalf("a write of the holder past the deadline: %v, want ErrLeaseLost", err)
	}
	c.must("exec INSERT INTO t VALUES (3)")
	cnt.down.Store(0)
	waitOK(t, a, "exec INSERT INTO t VALUES (4)")
	a.kill()
	c.must("skew 60s")
	// It takes the lock of the staging, and waits for the lease the killed
	// holder left, until 30s after it first saw it.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(c.must("status"), `"Phase":"waiting-lease"`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the follower did not wait for the lease")
		}
	}
	c.must("skew 91s")
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(c.must("status"), `"Phase":"replicating"`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the follower did not take over")
		}
	}
	c.must("exec INSERT INTO t VALUES (5)")
	if out := c.must("sync 10000"); out == "0" {
		t.Fatal("no upload after the takeover")
	}
	if n := count(t, cfg, "t"); n != 4 {
		t.Fatalf("%d rows in the replica, want 4", n)
	}
}

// waitOK runs command in p until it succeeds, up to 20s.
func waitOK(t *testing.T, p *proc, command string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, err := p.do(command)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", command, err)
		}
	}
}

// A store that does not refuse a write over another ETag (here a proxy that
// answers every PUT with If-Match itself) fails Start under a lease, with
// ErrNoConditionalWrites that names If-Match.
func TestLeaseProbeIfMatch(t *testing.T) {
	cfg := leaseConfig(t)
	u, err := url.Parse(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	target, err := url.Parse(q.Get("endpoint"))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		host := req.Host
		director(req)
		req.Host = host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut && req.Header.Get("If-Match") != "" {
			io.Copy(io.Discard, req.Body)
			w.Header().Set("ETag", `"ignored"`)
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	defer srv.Close()
	q.Set("endpoint", srv.URL)
	u.RawQuery = q.Encode()
	cfg.URL = u.String()
	db := openApp(t, onMachine(t))
	_, err = start(context.Background(), db, cfg.store(), cfg.options())
	if !errors.Is(err, ErrNoConditionalWrites) || !strings.Contains(err.Error(), "If-Match") {
		t.Fatalf("Start: %v, want ErrNoConditionalWrites naming If-Match", err)
	}
}

// Lease and SingleWriter together fail Start at once.
func TestLeaseWithSingleWriter(t *testing.T) {
	cfg := leaseConfig(t)
	cfg.SingleWriter = true
	db := openApp(t, onMachine(t))
	_, err := start(context.Background(), db, cfg.store(), cfg.options())
	if err == nil || !strings.Contains(err.Error(), "SingleWriter") {
		t.Fatalf("Start: %v", err)
	}
}

// litestreamLease is the Lease of Litestream's leaser.go.
type litestreamLease struct {
	Generation int64     `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
	Owner      string    `json:"owner,omitempty"`
	ETag       string    `json:"-"`
}

func (l *litestreamLease) IsExpired() bool { return time.Now().After(l.ExpiresAt) }

// lock.json decodes as Litestream's Lease: held while the lease is, and
// expired once it is let go.
func TestLeaseLitestreamFormat(t *testing.T) {
	cfg := leaseConfig(t)
	db := openApp(t, onMachine(t))
	r := startOn(t, db, cfg)
	c, path := client(t, cfg)
	read := func() litestreamLease {
		body, _, err := c.ReadSmall(context.Background(), path+"/lock.json", 1<<16)
		if err != nil {
			t.Fatal(err)
		}
		var l litestreamLease
		if err := json.Unmarshal(body, &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	if l := read(); l.IsExpired() || l.Generation != 1 || l.Owner != r.lease.owner {
		t.Fatalf("held: %+v", l)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if l := read(); !l.IsExpired() || l.Owner != "" {
		t.Fatalf("released: %+v", l)
	}
}

// Without Lease, there is no lock.json, no lease file, and writes are never
// refused for a lease.
func TestLeaseOffNoCost(t *testing.T) {
	cfg := multiConfig(t)
	name := onMachine(t)
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{r, db})
	c, path := client(t, cfg)
	if _, err := c.Head(context.Background(), path+"/"+leaseName); !errors.Is(err, s3.ErrNotFound) {
		t.Errorf("lock.json: %v, want none", err)
	}
	if _, err := os.Stat(filepath.Join(name+"-replica", "lease")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lease file: %v, want none", err)
	}
	if s := r.Status(); s.Lease != nil {
		t.Errorf("Status.Lease: %+v, want nil", s.Lease)
	}
	skew(t, time.Hour)
	run(t, db, "INSERT INTO t VALUES (2)")
}

// stagedHas says the staged files entries hold the one of txid.
func stagedHas(entries []os.DirEntry, txid uint64) bool {
	for _, e := range entries {
		if _, max, err := ltx.ParseFilename(e.Name()); err == nil && uint64(max) == txid {
			return true
		}
	}
	return false
}

// startAfterSilence starts replicating db while another machine holds the
// lease and does not renew it: once Start waits, the clock moves on 31
// seconds, and Start takes over.
func startAfterSilence(t *testing.T, db *sql.DB, cfg config, opts ...Option) *replicator {
	t.Helper()
	errc := startAsync(context.Background(), db, cfg, opts...)
	waitPhase(t, db, PhaseWaitingLease)
	skew(t, replhook.ClockSkew()+31*time.Second)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	return replicatorOf(t, db)
}

// A renewal whose answers are all lost went through: the next renewal, sent
// with the ETag before it, gets 412 and finds the record of this process
// there. The lease is not lost.
func TestLeaseRenewLostAnswer(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	var got events
	db := openApp(t, onMachine(t))
	r := startOn(t, db, cfg, OnEvent(got.add))
	_, before := lockRecord(t, cfg)
	// The PUTs of one renewal, its tries too, reach the store and lose
	// their answer.
	cnt.lose.Store(3)
	for deadline := time.Now().Add(10 * time.Second); cnt.lose.Load() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the renewals sent no PUT")
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r.lease.mu.Lock()
		etag := r.lease.etag
		r.lease.mu.Unlock()
		if _, now := lockRecord(t, cfg); etag == now && now != before {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the renewals did not go on")
		}
	}
	time.Sleep(5 * testLeaseTiming.renew)
	for _, k := range got.kinds() {
		if k == EventLeaseLost {
			t.Fatal("the lease was taken for lost")
		}
	}
	run(t, db, "INSERT INTO t VALUES (1)")
	if s := r.Status(); s.Err != nil || s.Lease.Refusing {
		t.Fatalf("Status: %v, %+v", s.Err, s.Lease)
	}
}
