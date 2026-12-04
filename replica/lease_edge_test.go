// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/replhook"
)

// leaseOf is a lease of the replica of cfg for a database of its own, as
// another machine would take it.
func leaseOf(t *testing.T, cfg config) *lease {
	t.Helper()
	c, path := client(t, cfg)
	db := filepath.Join(t.TempDir(), "app.db")
	return newLease(c, path, cfg.URL, db, replhook.NewGate(db), testLeaseTiming, nil)
}

// Two takings of the lease by one process, or by two machines of the same
// host name and pid, are two owners: only one of them takes the lease.
func TestLeaseOwnerPerTaking(t *testing.T) {
	cfg := leaseConfig(t)
	a, b := leaseOf(t, cfg), leaseOf(t, cfg)
	if a.owner == b.owner {
		t.Fatalf("one owner for two takings: %s", a.owner)
	}
	took := 0
	for _, l := range []*lease{a, b} {
		ok, err := l.take(context.Background(), "", 1)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			took++
		}
	}
	if took != 1 {
		t.Fatalf("%d takings of generation 1, want 1", took)
	}
}

// A lease lost while Start takes the next TXID fails Start: it never says
// ready with writes refused for good.
func TestLeaseLostDuringFence(t *testing.T) {
	cfg := leaseConfig(t)
	db := openApp(t, onMachine(t))
	other := leaseOf(t, cfg)
	lost := make(chan struct{})
	_, err := start(context.Background(), db, cfg.store(), append(cfg.options(), OnEvent(func(e Event) {
		if e.Kind == EventLeaseLost {
			close(lost)
		}
	}), func(o *options) {
		o.fenceHook = func() {
			_, tag := lockRecord(t, cfg)
			if ok, err := other.take(context.Background(), tag, 2); !ok || err != nil {
				t.Errorf("the other machine's taking: %v, %v", ok, err)
			}
			select {
			case <-lost:
			case <-time.After(5 * time.Second):
				t.Error("the renewal did not find the lease lost")
			}
		}
	}))
	if !errors.Is(err, ErrLeaseLost) && !errors.Is(err, ErrConflict) {
		t.Fatalf("Start: %v, want the lease lost", err)
	}
}

// A renewal whose answers were lost and whose check of lock.json fails is
// not a loss: the next renewal goes on.
func TestLeaseRenewCheckFails(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	var got events
	db := openApp(t, onMachine(t))
	r := startOn(t, db, cfg, OnEvent(got.add))
	serve := func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+leaseName) {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	cnt.serve.Store(&serve)
	cnt.lose.Store(3)
	for deadline := time.Now().Add(10 * time.Second); cnt.lose.Load() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the renewals sent no PUT")
		}
	}
	// Longer than the tries of a GET.
	time.Sleep(5 * time.Second)
	cnt.serve.Store(nil)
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

// A store that answers a PUT with no ETag cannot hold a lease: a release
// with no ETag would write over anyone's lease.
func TestLeaseNoETag(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	strip := func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodPut || req.URL.RawQuery != "" {
			return false
		}
		cnt.proxy.ServeHTTP(&noETag{ResponseWriter: w}, req)
		return true
	}
	cnt.serve.Store(&strip)
	db := openApp(t, onMachine(t))
	_, err := start(context.Background(), db, cfg.store(), cfg.options())
	if !errors.Is(err, ErrNoConditionalWrites) || !strings.Contains(err.Error(), "ETag") {
		t.Fatalf("Start: %v, want ErrNoConditionalWrites naming the ETag", err)
	}
}

// noETag drops the ETag of the answer it writes.
type noETag struct{ http.ResponseWriter }

func (w *noETag) WriteHeader(code int) {
	w.Header().Del("ETag")
	w.ResponseWriter.WriteHeader(code)
}

// Writes of the process stop for good as db.Close starts its last
// staging: a renewal that goes through meanwhile does not let a write of
// another sql.DB of the file go again.
func TestLeaseCloseStopsRenewals(t *testing.T) {
	cfg := leaseConfig(t)
	name := onMachine(t)
	a := openApp(t, name)
	other := openApp(t, name)
	var inserted error
	startOn(t, a, cfg, func(o *options) {
		o.closeHook = func() {
			time.Sleep(4 * testLeaseTiming.renew)
			_, inserted = other.Exec("INSERT INTO t VALUES (72)")
		}
	})
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a write as db.Close uploads the last", inserted)
	if n := rows(t, other); n != 0 {
		t.Fatalf("%d rows, want 0", n)
	}
}

// The lease holds the process that holds it, and no other: a process of
// the machine that never calls Start writes once the lease ended too. Its
// writes stay in the local database (docs/replication.md).
func TestLeaseOtherProcessNotHeld(t *testing.T) {
	cfg := leaseConfig(t)
	name := onMachine(t)
	a := openApp(t, name)
	startOn(t, a, cfg)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	p := startProc(t, cfg)
	p.must("open " + name)
	p.must("exec INSERT INTO t VALUES (71)")
}

// A database whose replicator held a lease opens again with a DSN that
// writes, as the docs show: nothing of the lease is left beside it.
func TestLeaseReopenDSNPragma(t *testing.T) {
	cfg := leaseConfig(t)
	name := onMachine(t)
	a := openApp(t, name)
	startOn(t, a, cfg)
	run(t, a, "INSERT INTO t VALUES (1)")
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open("file:" + name + "?_pragma=user_version(3)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (2)")
}

// A follower whose Lease differs from the holder's fails Start: with one
// holder leasing and the other not, the lease would hold for one and not
// for the other.
func TestLeaseFollowerOptionsMatch(t *testing.T) {
	cfg := leaseConfig(t)
	plain := cfg
	plain.lease = false
	for _, c := range []struct {
		name         string
		holder       string
		follower     config
		holderLeases bool
	}{
		{"holder plain", "start", cfg, false},
		{"holder leased", "start-lease", plain, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := onMachine(t)
			p := startProc(t, cfg)
			p.must("open " + name)
			p.must(c.holder + " " + cfg.URL)
			db := openApp(t, name)
			_, err := start(context.Background(), db, c.follower.store(), c.follower.options())
			if err == nil || !strings.Contains(err.Error(), "Lease") {
				t.Fatalf("Start of a follower with other options: %v", err)
			}
		})
	}
}

// The cleanups of Start end with its context: a release of the lease that
// the store holds, after Start failed, ends with it.
func TestLeaseStartCleanupBounded(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	release := make(chan struct{})
	defer close(release)
	var failed atomic.Bool
	hold := func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.RawQuery, "fence"):
			// The markers cannot be read: Start fails, and lets the lease go.
			failed.Store(true)
			http.Error(w, "denied", http.StatusForbidden)
			return true
		case req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/"+leaseName) && failed.Load():
			<-release
			return true
		}
		return false
	}
	cnt.serve.Store(&hold)
	db := openApp(t, onMachine(t))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	began := time.Now()
	if _, err := start(ctx, db, cfg.store(), cfg.options()); err == nil {
		t.Fatal("Start with the markers unreadable: no error")
	}
	if !failed.Load() {
		t.Fatal("the markers were not read")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("Start took %v, its context 2s", took)
	}
}

// The level 0 file that took the next TXID at a takeover is never deleted:
// an upload of the old holder held up until after a compaction, at that
// TXID, still meets it and is refused.
func TestLeaseFenceKeyKept(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.manual, cfg.lease = true, true
	a := openApp(t, onMachine(t))
	freeze, _ := frozen()
	ra := startOn(t, a, cfg, freeze)
	run(t, a, "INSERT INTO t VALUES (111)")
	if err := ra.c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	b := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	rb := startAfterSilence(t, b, cfg)
	fence := rb.uploaded()
	run(t, b, "INSERT INTO t VALUES (222)")
	syncNow(t, &testReplica{rb, b})
	if did, err := rb.compact(ctx, 0, 1); err != nil || !did {
		t.Fatal(did, err)
	}
	if _, err := rb.dropLevel0(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	key := levelKey(ra.path, 0, fence, fence)
	if _, err := ra.client.Head(ctx, key); err != nil {
		t.Fatalf("the level 0 file of the takeover: %v", err)
	}
	// The old holder's upload of that TXID, held up until now.
	if err := ra.upload(ctx); !errors.Is(err, ErrConflict) {
		t.Fatalf("the old holder's upload: %v, want ErrConflict", err)
	}
}

// sqlite.Stats says Start waits for the lease, and who holds it, as Status
// does.
func TestLeaseWaitInStats(t *testing.T) {
	cfg := leaseConfig(t)
	a := openApp(t, onMachine(t))
	ra := startOn(t, a, cfg)
	name := onMachine(t)
	b := openApp(t, name)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := startAsync(ctx, b, cfg)
	waitPhase(t, b, PhaseWaitingLease)
	f := reported(t, name)
	if f == nil || f.Replica == nil || f.Replica.Phase != "waiting-lease" || f.Replica.LeaseHolder != ra.lease.owner {
		t.Fatalf("sqlite.Stats of the database that waits: %+v", f)
	}
	cancel()
	<-errc
	if f := reported(t, name); f != nil && f.Replica != nil {
		t.Fatalf("sqlite.Stats after Start failed: %+v", f.Replica)
	}
}

// A renewal that db.Close stops while it waits for its answer may have gone
// through, moving the ETag: the release still lets the lease go.
func TestLeaseReleaseAfterStoppedRenewal(t *testing.T) {
	cfg, cnt := countingStore(t, leaseConfig(t))
	db := openApp(t, onMachine(t))
	startOn(t, db, cfg)
	held := make(chan struct{})
	var once sync.Once
	hold := func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, "/"+leaseName) {
			return false
		}
		done := false
		once.Do(func() {
			// The renewal reaches the store, and its answer waits until
			// the client gave up on it.
			cnt.proxy.ServeHTTP(httptest.NewRecorder(), req)
			close(held)
			<-req.Context().Done()
			done = true
		})
		return done
	}
	cnt.serve.Store(&hold)
	<-held
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if rec, _ := lockRecord(t, cfg); !rec.released() {
		t.Fatalf("lock.json after db.Close: %+v, want released", rec)
	}
}

// The level 0 file of a fence, kept once retention let go of the files
// around it, neither stops nor misleads the work on the replica: the next
// compactions, snapshots and retention go on, and a restore to a time
// before the oldest snapshot kept finds no state, as without the file.
func TestLeaseFenceAfterRetention(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.manual, cfg.lease = true, true
	cfg.schedule = nil // levels of 1 minute and 1 hour
	db := openApp(t, onMachine(t))
	r := startOn(t, db, cfg)
	early := time.Now()
	time.Sleep(10 * time.Millisecond)
	// The Start of an empty replica took TXID 1 as its fence.
	for i := range 2 {
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
		syncNow(t, &testReplica{r, db})
		if did, err := r.compact(ctx, 0, 1); err != nil || !did {
			t.Fatalf("compacting into level 1: %v, %v", did, err)
		}
		if did, err := r.compact(ctx, 1, 2); err != nil || !did {
			t.Fatalf("compacting into level 2: %v, %v", did, err)
		}
		if _, err := r.snapshot(ctx, time.Now().Add(time.Duration(2*(i+1))*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(6 * 24 * time.Hour)
	if _, err := r.retain(ctx, later); err != nil {
		t.Fatal(err)
	}
	c, path := client(t, cfg)
	if _, err := c.Head(ctx, levelKey(path, 0, 1, 1)); err != nil {
		t.Fatalf("the level 0 file of the fence: %v", err)
	}
	run(t, db, "INSERT INTO t VALUES (3)")
	syncNow(t, &testReplica{r, db})
	for i := range 3 {
		r.sched.now = func() time.Time { return later.Add(time.Duration(i+1) * time.Hour) }
		if _, err := r.maintain(ctx); err != nil {
			t.Fatalf("maintain %d after retention: %v", i, err)
		}
	}
	if _, err := restore(ctx, filepath.Join(t.TempDir(), "early.db"), cfg, restoreAt{At: early}); err == nil {
		t.Fatal("a restore to a time before the oldest snapshot kept found a state")
	}
	if n := count(t, cfg, "t"); n != 3 {
		t.Fatalf("%d rows in the replica, want 3", n)
	}
}

// A Start that lost the lease while it took the next TXID uploads nothing
// more: its file of that TXID would take it from the machine that holds
// the lease now, whose write of that TXID could then never be uploaded.
func TestLeaseLostStarterUploadsNoFence(t *testing.T) {
	ctx := context.Background()
	cfg, cnt := countingStore(t, leaseConfig(t))
	cfg.manual = true
	nameB := onMachine(t)
	b := openApp(t, nameB)
	rb := startOn(t, b, cfg)
	run(t, b, "INSERT INTO t VALUES (1)")
	syncNow(t, &testReplica{rb, b})
	// The write of row 2 stays staged on B, and the lease is not let go:
	// the store refuses every PUT as B closes.
	run(t, b, "INSERT INTO t VALUES (2)")
	if err := rb.c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	down := func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPut {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	cnt.serve.Store(&down)
	b.Close()
	cnt.serve.Store(nil)

	// A, a new machine, takes the lease and stops before its fence, with
	// its renewals frozen.
	a := openApp(t, filepath.Join(t.TempDir(), "a.db"))
	aAtFence, aGoOn, aLost := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var lostOnce sync.Once
	freeze, freezing := frozen()
	aErr := startAsync(ctx, a, cfg, freeze, OnEvent(func(e Event) {
		if e.Kind == EventLeaseLost {
			lostOnce.Do(func() { close(aLost) })
		}
	}), func(o *options) {
		o.fenceHook = func() {
			close(aAtFence)
			<-aGoOn
		}
	})
	waitPhase(t, a, PhaseWaitingLease)
	skew(t, replhook.ClockSkew()+2*testLeaseTiming.ttl)
	<-aAtFence

	// B starts again, and takes the lease over from A.
	b = openApp(t, nameB)
	bAtFence, bGoOn := make(chan struct{}), make(chan struct{})
	bErr := startAsync(ctx, b, cfg, func(o *options) {
		o.fenceHook = func() {
			close(bAtFence)
			<-bGoOn
		}
	})
	waitPhase(t, b, PhaseWaitingLease)
	skew(t, replhook.ClockSkew()+2*testLeaseTiming.ttl)
	<-bAtFence

	// A's renewal finds the lease lost, then A goes on with its fence.
	<-freezing
	select {
	case <-aLost:
	case <-time.After(5 * time.Second):
		t.Fatal("A did not find the lease lost")
	}
	close(aGoOn)
	if err := <-aErr; !errors.Is(err, ErrConflict) {
		t.Fatalf("A's Start: %v, want ErrConflict", err)
	}
	close(bGoOn)
	if err := <-bErr; err != nil {
		t.Fatalf("B's Start, which holds the lease: %v", err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	if n := count(t, cfg, "t"); n != 2 {
		t.Fatalf("%d rows in the replica, want 2", n)
	}
}

// The check of If-Match leaves its object, as the check of If-None-Match
// does (probe): on MinIO, deleting the last object under path/probe/
// removes the folder as another process's check writes into it.
func TestLeaseProbeKept(t *testing.T) {
	cfg := testConfig(t)
	c, path := client(t, cfg)
	ctx := context.Background()
	if err := probeIfMatch(ctx, c, path); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, err := range c.List(ctx, path+"/probe/", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 1 {
		t.Fatalf("%d objects of the check left, want 1", n)
	}
}
