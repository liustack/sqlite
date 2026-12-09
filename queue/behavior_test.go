// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

// The tests of this file hold the queue to what it promises through its
// API and Stats only, whatever the tables it keeps the messages in.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/powerloss"
	"github.com/liustack/sqlite/internal/vfs"
)

// statsOf gives the stats of each subscription of q, by name.
func statsOf(t *testing.T, q *Queue) map[string]SubStats {
	t.Helper()
	all, err := q.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]SubStats{}
	for _, s := range all {
		out[s.Sub] = s
	}
	return out
}

// empty says that no subscription of q has a message: none waits, none is
// delayed, held or dead.
func empty(t *testing.T, q *Queue) bool {
	t.Helper()
	for _, s := range statsOf(t, q) {
		if s.Waiting+s.Delayed+s.Held+s.Dead > 0 {
			return false
		}
	}
	return true
}

// bodies keeps the bodies a handler got, with how many times each came.
type bodies struct {
	mu  sync.Mutex
	got map[string]int
}

func (b *bodies) add(body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.got == nil {
		b.got = map[string]int{}
	}
	b.got[body]++
}

// all gives the bodies got and how many times each came.
func (b *bodies) all() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.got)
}

// Each subscription handles each message at least once, also one delayed,
// one with a key and one whose handler failed the first time. Once every
// handler returned nil, no subscription has a message left.
func TestEverySubscriptionHandlesEach(t *testing.T) {
	for _, subs := range [][]string{nil, {"a", "b", "c"}} {
		t.Run(fmt.Sprint(len(subs), " named"), func(t *testing.T) {
			db := openDB(t)
			var opts []Option
			if len(subs) > 0 {
				opts = append(opts, Subscriptions(subs...))
			}
			q := newQueue(t, db, "jobs", opts...)
			var want []string
			for i := range 40 {
				b := fmt.Sprint("m", i)
				var po []PublishOption
				switch i % 4 {
				case 1:
					po = append(po, Delay(50*time.Millisecond))
				case 2:
					po = append(po, Dedup("key "+b))
				}
				publish(t, q, b, po...)
				want = append(want, b)
			}
			fast := timed(func(t *timing) { t.backoff = func(int) time.Duration { return 10 * time.Millisecond } })
			names := subs
			if len(names) == 0 {
				names = []string{""}
			}
			got := map[string]*bodies{}
			for _, s := range names {
				b := &bodies{}
				got[s] = b
				var failed sync.Map
				h := func(ctx context.Context, m *Message) error {
					b.add(string(m.Body))
					if strings.HasSuffix(string(m.Body), "3") {
						if _, again := failed.LoadOrStore(string(m.Body), true); !again {
							return errors.New("the first time")
						}
					}
					return nil
				}
				co := []ConsumeOption{fast, Workers(4)}
				if s != "" {
					co = append(co, Sub(s))
				}
				consume(t, q, h, co...)
			}
			eventually(t, 20*time.Second, "each subscription handles each message", func() bool {
				for _, s := range names {
					if len(got[s].all()) < len(want) {
						return false
					}
				}
				return true
			})
			for _, s := range names {
				all := got[s].all()
				if have := slices.Sorted(maps.Keys(all)); !slices.Equal(have, slices.Sorted(slices.Values(want))) {
					t.Fatalf("subscription %q got %q, want %q", s, have, want)
				}
			}
			eventually(t, 10*time.Second, "no subscription has a message left", func() bool { return empty(t, q) })
			for _, s := range names {
				var do []DeadOption
				if s != "" {
					do = append(do, Sub(s))
				}
				if dead, err := q.Dead(t.Context(), 10, do...); err != nil || len(dead) != 0 {
					t.Fatalf("subscription %q: dead %v, %v", s, dead, err)
				}
			}
		})
	}
}

// A key is kept from Publish until keepKey after the last subscription
// handled its message: a Publish with it returns nil meanwhile and adds no
// message. Once keepKey has passed, the key lets a message in again.
func TestKeyKeptAfterEverySubscription(t *testing.T) {
	const keep = 2 * time.Second
	db := openDB(t)
	q := newQueue(t, db, "jobs", Subscriptions("a", "b"), limited(func(l *limits) { l.keepKey = keep }))
	waiting := func() map[string]int {
		out := map[string]int{}
		for s, st := range statsOf(t, q) {
			out[s] = st.Waiting + st.Delayed + st.Held
		}
		return out
	}
	publish(t, q, "first", Dedup("k"))
	publish(t, q, "second", Dedup("k"))
	if w := waiting(); w["a"] != 1 || w["b"] != 1 {
		t.Fatalf("after two messages with one key: %v, want 1 in each", w)
	}
	handled := func(sub string) {
		t.Helper()
		got := make(chan string, 10)
		r := consume(t, q, func(ctx context.Context, m *Message) error {
			got <- string(m.Body)
			return nil
		}, Sub(sub))
		if b := recv(t, got, "the message of "+sub); b != "first" {
			t.Fatalf("%s got %q", sub, b)
		}
		eventually(t, 5*time.Second, sub+" handled its message", func() bool { return waiting()[sub] == 0 })
		if err := r.stop(t, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	handled("a")
	// b has it still.
	publish(t, q, "third", Dedup("k"))
	if w := waiting(); w["a"] != 0 || w["b"] != 1 {
		t.Fatalf("with b still to handle it: %v", w)
	}
	handled("b")
	last := time.Now() // after b's result was written
	publish(t, q, "fourth", Dedup("k"))
	if since := time.Since(last); since >= keep {
		t.Fatalf("the Publish came %v after the last subscription handled the message, not within %v", since, keep)
	}
	if w := waiting(); w["a"] != 0 || w["b"] != 0 {
		t.Fatalf("within %v after every subscription handled it: %v, want no message", keep, w)
	}
	time.Sleep(time.Until(last.Add(keep + 100*time.Millisecond)))
	publish(t, q, "fifth", Dedup("k"))
	if w := waiting(); w["a"] != 1 || w["b"] != 1 {
		t.Fatalf("%v after every subscription handled it: %v, want the new message in each", keep, w)
	}
}

// The first named subscriptions get each message of the default
// subscription that is not handled: those that wait, those a handler of the
// default subscription holds, and the dead ones. Each named subscription
// gets each once, no more, no less.
func TestFirstSubscriptionsGetEveryMessage(t *testing.T) {
	db := openDB(t)
	p := newQueue(t, db, "orders")
	// Two dead messages.
	for i := range 2 {
		publish(t, p, fmt.Sprint("dead ", i))
	}
	r := consume(t, p, func(ctx context.Context, m *Message) error {
		return NoRetry(errors.New("never"))
	})
	eventually(t, 5*time.Second, "two dead messages", func() bool { return statsOf(t, p)[""].Dead == 2 })
	if err := r.stop(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	var live []string
	for i := range 30 {
		b := fmt.Sprint("live ", i)
		publish(t, p, b)
		live = append(live, b)
	}
	// A handler of the default subscription holds 3 of them, with a short
	// hold, so that the named subscriptions get them soon after.
	started := make(chan string, 3)
	held := &bodies{}
	r = consume(t, p, func(ctx context.Context, m *Message) error {
		held.add(string(m.Body))
		started <- string(m.Body)
		<-ctx.Done()
		return ctx.Err()
	}, Workers(3), timed(func(t *timing) { t.lease, t.renew = 2*time.Second, 200*time.Millisecond }))
	for range 3 {
		recv(t, started, "a handler of the default subscription")
	}
	q := newQueue(t, db, "orders", Subscriptions("a", "b"), limited(func(l *limits) { l.batch = 7 }))
	if err := r.wait(t, 15*time.Second); err == nil || !strings.Contains(err.Error(), "named subscriptions") {
		t.Fatalf("the Consume of the default subscription returned %v", err)
	}
	for _, s := range []string{"a", "b"} {
		st := statsOf(t, q)[s]
		if n := st.Waiting + st.Delayed + st.Held; n != len(live) || st.Dead != 2 {
			t.Fatalf("%s: %+v, want %d live and 2 dead", s, st, len(live))
		}
		dead, err := q.Dead(t.Context(), 10, Sub(s))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, m := range dead {
			names = append(names, string(m.Body))
		}
		if slices.Sort(names); !slices.Equal(names, []string{"dead 0", "dead 1"}) {
			t.Fatalf("%s: dead %q", s, names)
		}
		got := &bodies{}
		r := consume(t, q, func(ctx context.Context, m *Message) error {
			got.add(string(m.Body))
			return nil
		}, Sub(s), Workers(4))
		eventually(t, 15*time.Second, s+" handles its messages", func() bool {
			st := statsOf(t, q)[s]
			return len(got.all()) == len(live) && st.Waiting+st.Delayed+st.Held == 0
		})
		if err := r.stop(t, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		all := got.all()
		if have := slices.Sorted(maps.Keys(all)); !slices.Equal(have, slices.Sorted(slices.Values(live))) {
			t.Fatalf("%s got %q, want %q", s, have, live)
		}
		for b, n := range all {
			if n != 1 {
				t.Fatalf("%s got %q %d times", s, b, n)
			}
		}
	}
	if n := len(held.all()); n != 3 {
		t.Fatalf("the default subscription ran %d messages", n)
	}
}

// When the last named subscription is removed while the first declaration
// still hands messages over, those not handed over stay with the default
// subscription: none is lost, and none is there twice.
func TestUnsubscribeDuringHandOver(t *testing.T) {
	db := openDB(t)
	p := newQueue(t, db, "orders")
	const n = 30
	for i := range n {
		publish(t, p, fmt.Sprint("m ", i))
	}
	var handed int
	onHandOver(t, func() {
		if handed > 0 {
			return
		}
		// Once a batch went to a.
		if handed = statsOf(t, p)["a"].Waiting; handed == 0 {
			return
		}
		if err := p.Unsubscribe(t.Context(), "a"); err != nil {
			t.Error(err)
		}
	})
	newQueue(t, db, "orders", Subscriptions("a"), limited(func(l *limits) { l.batch = 4 }))
	handOverHook.Store(nil)
	if handed == 0 || handed >= n {
		t.Fatalf("a had %d messages as it was removed, want some of %d", handed, n)
	}
	st := statsOf(t, p)
	if _, ok := st["a"]; ok {
		t.Fatalf("a is still there: %v", st)
	}
	if w := st[""].Waiting; w != n-handed {
		t.Fatalf("the default subscription has %d messages, want %d: %d of %d went to a", w, n-handed, handed, n)
	}
	got := &bodies{}
	r := consume(t, p, func(ctx context.Context, m *Message) error {
		got.add(string(m.Body))
		return nil
	})
	eventually(t, 10*time.Second, "the default subscription handles its messages", func() bool {
		return len(got.all()) == n-handed && empty(t, p)
	})
	if err := r.stop(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for b, k := range got.all() {
		if k != 1 {
			t.Fatalf("%q came %d times", b, k)
		}
	}
	// Published from now on, messages go to the default subscription.
	publish(t, p, "after")
	if w := statsOf(t, p)[""].Waiting; w != 1 {
		t.Fatalf("after the last named subscription went: %d waiting", w)
	}
}

// The writes of the queue merge with each other (group commit): 64 Publish
// that wait for the write lock commit in one batch, and so do the results
// of 64 handlers.
func TestQueueWritesMerge(t *testing.T) {
	const n = 64
	db := openDB(t)
	if _, err := db.Exec(`CREATE TABLE h (x)`); err != nil {
		t.Fatal(err)
	}
	q := newQueue(t, db, "jobs")
	// lockFor holds the write lock until the writes of the queue wait for it,
	// then commits: they run in one batch after.
	lockFor := func(start func()) int64 {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`INSERT INTO h VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		w0 := writesOf(t, db)
		start()
		eventually(t, 10*time.Second, "the writes wait for the write lock", func() bool {
			return writesOf(t, db).LockWaits-w0.LockWaits >= n
		})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return w0.Merged
	}
	errs := make(chan error, n)
	m0 := lockFor(func() {
		for i := range n {
			go func() { errs <- q.Publish(context.Background(), []byte(strconv.Itoa(i))) }()
		}
	})
	for range n {
		if err := recv(t, errs, "a Publish"); err != nil {
			t.Fatal(err)
		}
	}
	if m := writesOf(t, db).Merged - m0; m != n {
		t.Fatalf("%d of %d Publish merged", m, n)
	}

	started := make(chan struct{}, n)
	release := make(chan struct{})
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		started <- struct{}{}
		<-release
		return nil
	}, Workers(n))
	for range n {
		recv(t, started, "a handler")
	}
	waitRounds() // the first round of Consume writes nothing more
	m0 = lockFor(func() { close(release) })
	eventually(t, 10*time.Second, "every result is written", func() bool { return empty(t, q) })
	if m := writesOf(t, db).Merged - m0; m != n {
		t.Fatalf("%d of %d results merged", m, n)
	}
	if err := r.stop(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A power loss at any moment while goroutines publish leaves each message
// whose Publish, or whose transaction, returned: a Consume of the database
// the power loss left gets it, and the message of each row of the program
// written in its transaction. POWERLOSS_POINTS sets the number of moments,
// 30 if not set.
func TestPowerLossKeepsPublished(t *testing.T) {
	if testing.Short() {
		t.Skip("plays many power losses")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "q.db")
	params := "_pragma=wal_autocheckpoint(25)"
	func() {
		db := openPath(t, path, params)
		newQueue(t, db, "jobs", Subscriptions("a", "b"))
		if _, err := db.Exec(`CREATE TABLE orders (body TEXT PRIMARY KEY) STRICT`); err != nil {
			t.Fatal(err)
		}
		waitRounds()
		db.Close()
	}()
	start, err := powerloss.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var log []plEvent
	add := func(e plEvent) {
		mu.Lock()
		log = append(log, e)
		mu.Unlock()
	}
	prefix := dir + string(filepath.Separator)
	vfs.SetTrace(func(c vfs.Change) {
		if strings.HasPrefix(c.Path, prefix) {
			add(plEvent{Change: c})
		}
	})
	t.Cleanup(func() { vfs.SetTrace(nil) })

	db := openPath(t, path, params)
	q := newQueue(t, db, "jobs")
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 30 {
				body := fmt.Sprintf("%d-%d", g, i)
				if i%2 == 0 {
					if err := q.Publish(t.Context(), []byte(body)); err != nil {
						t.Error(err)
						return
					}
					add(plEvent{published: body})
					continue
				}
				err := func() error {
					tx, err := db.Begin()
					if err != nil {
						return err
					}
					defer tx.Rollback() // when it fails
					if _, err := tx.Exec(`INSERT INTO orders (body) VALUES (?)`, body); err != nil {
						return err
					}
					if err := q.PublishTx(t.Context(), tx, []byte(body)); err != nil {
						return err
					}
					return tx.Commit()
				}()
				if err != nil {
					t.Error(err)
					return
				}
				add(plEvent{published: body})
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	waitRounds()
	db.Close()
	vfs.SetTrace(nil)

	points := 30
	if n, err := strconv.Atoi(os.Getenv("POWERLOSS_POINTS")); err == nil && n > 0 {
		points = n
	}
	seed := rand.Uint64()
	rng := rand.New(rand.NewPCG(seed, 3))
	at := map[int]bool{len(log): true}
	for range points {
		at[1+rng.IntN(len(log))] = true
	}
	tmp := t.TempDir()
	played := 0
	published := map[string]bool{}
	for k := 1; k <= len(log); k++ {
		if e := log[k-1]; e.published != "" {
			published[e.published] = true
		} else if err := start.Apply(k-1, e.Change); err != nil {
			t.Fatal(err)
		}
		if !at[k] {
			continue
		}
		for kind := range powerloss.Kinds {
			played++
			sub := filepath.Join(tmp, strconv.Itoa(played))
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, b := range start.Crash(kind, true, rng) {
				if err := os.WriteFile(filepath.Join(sub, name), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := plPublished(t, filepath.Join(sub, "q.db"), published); err != nil {
				t.Fatalf("power loss after entry %d of %d, %s (seed %d): %v", k-1, len(log), powerloss.KindNames[kind], seed, err)
			}
			os.RemoveAll(sub)
		}
	}
	t.Logf("%d entries, %d messages, %d power losses played", len(log), len(published), played)
}

// plPublished opens the database a power loss left at path and says what is
// wrong with it: it must pass integrity_check, and each subscription must
// hand out each message published, and the message of each row of the
// program, once.
func plPublished(t *testing.T, path string, published map[string]bool) error {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		return err
	}
	defer func() {
		waitRounds()
		db.Close()
	}()
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		return fmt.Errorf("integrity_check: %q, %v", ok, err)
	}
	orders, err := plSet(db, `SELECT body FROM orders`)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	q, err := New(ctx, db, "jobs")
	if err != nil {
		return err
	}
	for _, s := range []string{"a", "b"} {
		got := &bodies{}
		cctx, stop := context.WithCancel(ctx)
		var ended atomic.Pointer[error]
		done := make(chan struct{})
		go func() {
			defer close(done)
			err := q.Consume(cctx, func(ctx context.Context, m *Message) error {
				got.add(string(m.Body))
				return nil
			}, Sub(s), Workers(8))
			ended.Store(&err)
		}()
		for {
			st, err := q.Stats(ctx)
			if err != nil {
				stop()
				return err
			}
			left := 0
			for _, x := range st {
				if x.Sub == s {
					left = x.Waiting + x.Delayed + x.Held
				}
			}
			if left == 0 || ctx.Err() != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		stop()
		<-done
		if err := *ended.Load(); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("Consume of %s: %v", s, err)
		}
		all := got.all()
		for b := range published {
			if all[b] != 1 {
				return fmt.Errorf("message %s was published, and %s got it %d times", b, s, all[b])
			}
		}
		for b := range orders {
			if all[b] != 1 {
				return fmt.Errorf("the row of orders of %s is there, and %s got its message %d times", b, s, all[b])
			}
		}
	}
	return nil
}
