// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRandom runs operations picked at random on one queue, one after the
// other, while Consumes run: Publish and PublishTx, some with Dedup or
// Delay, some transactions rolled back, Consumes started and stopped
// (also of dead messages), subscriptions declared and removed, dead
// messages requeued and deleted, and the database closed and opened
// again. The handlers succeed, fail, panic, return NoRetry or RetryIn, or
// run past MaxRun, as the seed says for each message, subscription and
// attempt. At the end the messages left are handled, and each message
// published must have one of the three ends the docs give, for each
// subscription it went to: handled, dead, or removed by a rule the docs
// name (Unsubscribe, Delete, a handler of dead messages). A message that
// Dedup left out or whose transaction was rolled back must never come.
//
// The seed is in the log of a failure. QUEUE_SEED runs that seed again,
// and QUEUE_STRESS runs 3,000 operations instead of 250. The order in
// which the goroutines run is not the seed's, so a seed may not fail
// again.
func TestRandom(t *testing.T) {
	t.Parallel()
	seed := rand.Uint64()
	if s := os.Getenv("QUEUE_SEED"); s != "" {
		var err error
		if seed, err = strconv.ParseUint(s, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("seed %d", seed)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("QUEUE_SEED=%d", seed)
		}
	})
	r := &randomRun{
		t: t, seed: seed, rng: rand.New(rand.NewPCG(seed, 0)),
		path:    filepath.Join(t.TempDir(), "q.db"),
		newOpts: []Option{limited(func(l *limits) { l.every = 100 * time.Millisecond })},
		msgs:    map[string]*sent{}, ghosts: map[string]string{}, keys: map[string]bool{},
		orders: map[string]bool{}, unsubs: map[string][]int{},
		handled: map[pair]bool{}, deadHandled: map[pair]bool{}, deleted: map[pair]bool{}, seen: map[string]bool{},
	}
	r.open()
	if _, err := r.db.Exec(`CREATE TABLE orders (body TEXT PRIMARY KEY) STRICT`); err != nil {
		t.Fatal(err)
	}
	ops := []struct {
		weight int
		do     func()
	}{
		{30, r.publish},
		{10, r.publishTx},
		{6, r.startConsume},
		{4, r.stopConsume},
		{3, r.declare},
		{2, r.unsubscribe},
		{3, r.requeue},
		{2, r.delete},
		{1, r.reopen},
		{5, func() { time.Sleep(time.Duration(10+r.rng.IntN(50)) * time.Millisecond) }},
	}
	total := 0
	for _, o := range ops {
		total += o.weight
	}
	for r.op = 1; r.op <= sized(250, 3000); r.op++ {
		k := r.rng.IntN(total)
		for _, o := range ops {
			if k -= o.weight; k < 0 {
				o.do()
				break
			}
		}
		r.reap()
		if t.Failed() {
			t.FailNow()
		}
	}
	r.drain()
	r.check()
}

// pair is a message, by its body, in a subscription.
type pair struct{ body, sub string }

// sent is a message published: at which operation, to which subscriptions
// ("" for the default one).
type sent struct {
	op   int
	subs []string
}

// declared is a New that gave the queue its first named subscriptions.
type declared struct {
	op   int
	subs []string
}

// runner is a Consume of the test, started at operation op.
type runner struct {
	sub    string
	dead   bool
	op     int
	cancel context.CancelFunc
	ended  chan struct{}
	err    error
}

type randomRun struct {
	t       *testing.T
	seed    uint64
	rng     *rand.Rand
	path    string
	newOpts []Option
	db      *sql.DB
	q       *Queue
	op      int
	n       int // the messages so far, for their bodies
	running []*runner

	// What the test expects. Only the goroutine of the test changes it.
	subs   []string          // the named subscriptions now
	msgs   map[string]*sent  // the messages published, by body
	ghosts map[string]string // the bodies that must never come, and why
	keys   map[string]bool   // the keys taken: Dedup leaves a message with one out
	orders map[string]bool   // the rows of orders that must be there, and not be
	unsubs map[string][]int  // the operations that removed each subscription
	firsts []declared

	// What the handlers did.
	mu          sync.Mutex
	handled     map[pair]bool // a handler returned nil
	deadHandled map[pair]bool // a handler of dead messages returned nil
	deleted     map[pair]bool // Delete was given its ID while it was dead
	seen        map[string]bool
}

func (r *randomRun) open() {
	r.db = openPath(r.t, r.path)
	q, err := New(r.t.Context(), r.db, "jobs", r.newOpts...)
	if err != nil {
		r.t.Fatal(err)
	}
	r.q = q
}

// current is where a message published now goes.
func (r *randomRun) current() []string {
	if len(r.subs) == 0 {
		return []string{""}
	}
	return slices.Clone(r.subs)
}

// body is the body of a new message.
func (r *randomRun) body() string {
	r.n++
	return fmt.Sprint("m", r.n)
}

// pubOpts picks the options of a message: a key in one of four, of 100, and
// a delay in one of five.
func (r *randomRun) pubOpts() (opts []PublishOption, key string) {
	if r.rng.IntN(4) == 0 {
		key = fmt.Sprint("k", r.rng.IntN(100))
		opts = append(opts, Dedup(key))
	}
	if r.rng.IntN(5) == 0 {
		opts = append(opts, Delay(time.Duration(r.rng.IntN(200))*time.Millisecond))
	}
	return opts, key
}

func (r *randomRun) publish() {
	body := r.body()
	opts, key := r.pubOpts()
	if err := r.q.Publish(r.t.Context(), []byte(body), opts...); err != nil {
		r.t.Fatalf("op %d: Publish: %v", r.op, err)
	}
	// A key is kept from the first message with it on, and for 24 hours
	// after no subscription has it: for the whole test.
	if key != "" && r.keys[key] {
		r.ghosts[body] = "left out by Dedup"
		return
	}
	if key != "" {
		r.keys[key] = true
	}
	r.msgs[body] = &sent{op: r.op, subs: r.current()}
}

// publishTx publishes 1 to 3 messages in a transaction that also inserts
// each body into orders, and commits it, or in three of ten rolls it back.
func (r *randomRun) publishTx() {
	tx, err := r.db.Begin()
	if err != nil {
		r.t.Fatal(err)
	}
	commit := r.rng.IntN(10) < 7
	keys := map[string]bool{}
	type one struct {
		body   string
		dedups bool
	}
	var all []one
	for range 1 + r.rng.IntN(3) {
		body := r.body()
		opts, key := r.pubOpts()
		if _, err := tx.Exec(`INSERT INTO orders (body) VALUES (?)`, body); err != nil {
			r.t.Fatal(err)
		}
		if err := r.q.PublishTx(r.t.Context(), tx, []byte(body), opts...); err != nil {
			r.t.Fatalf("op %d: PublishTx: %v", r.op, err)
		}
		all = append(all, one{body, key != "" && (r.keys[key] || keys[key])})
		if key != "" {
			keys[key] = true
		}
	}
	if !commit {
		if err := tx.Rollback(); err != nil {
			r.t.Fatal(err)
		}
		for _, o := range all {
			r.ghosts[o.body] = "rolled back"
			r.orders[o.body] = false
		}
		return
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("op %d: commit: %v", r.op, err)
	}
	for k := range keys {
		r.keys[k] = true
	}
	for _, o := range all {
		r.orders[o.body] = true
		if o.dedups {
			r.ghosts[o.body] = "left out by Dedup"
		} else {
			r.msgs[o.body] = &sent{op: r.op, subs: r.current()}
		}
	}
}

// timing is what the Consumes of the test wait: short, so that holds end,
// failed messages come again and stuck workers give up within the test.
func (r *randomRun) timing() ConsumeOption {
	return timed(func(t *timing) {
		t.lease, t.renew, t.poll = 400*time.Millisecond, 100*time.Millisecond, 50*time.Millisecond
		t.shutdown, t.cancelled, t.stuck = 100*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
		t.giveUp = 5 * time.Second
		t.retryWait = [2]time.Duration{5 * time.Millisecond, 50 * time.Millisecond}
		t.backoff = func(int) time.Duration { return 10 * time.Millisecond }
	})
}

// handler is the handler of a Consume of sub: what it does with a message
// the seed says, by its body and attempt.
func (r *randomRun) handler(sub string, dead bool) func(context.Context, *Message) error {
	return func(ctx context.Context, m *Message) error {
		body := string(m.Body)
		r.mu.Lock()
		r.seen[body] = true
		r.mu.Unlock()
		h := fnv.New64a()
		fmt.Fprint(h, sub, "/", body, "/", m.Attempt, "/", dead)
		c := rand.New(rand.NewPCG(r.seed, h.Sum64()))
		done := func(set map[pair]bool) error {
			r.mu.Lock()
			set[pair{body, sub}] = true
			r.mu.Unlock()
			return nil
		}
		if dead {
			if c.IntN(2) == 0 {
				return done(r.deadHandled)
			}
			return errors.New("the handler of dead messages fails")
		}
		switch k := c.IntN(100); {
		case k < 45:
			return done(r.handled)
		case k < 60:
			return errors.New("fails")
		case k < 67:
			panic("the handler panics")
		case k < 72:
			return NoRetry(errors.New("fails for good"))
		case k < 80:
			return RetryIn(time.Duration(10+c.IntN(70)) * time.Millisecond)
		case k < 86:
			// Past MaxRun, its context ignored.
			time.Sleep(time.Duration(150+c.IntN(150)) * time.Millisecond)
			return errors.New("ran past MaxRun")
		default:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(c.IntN(20)) * time.Millisecond):
				return done(r.handled)
			}
		}
	}
}

// start starts a Consume of sub with the handler h.
func (r *randomRun) start(sub string, dead bool, h func(context.Context, *Message) error, opts ...ConsumeOption) *runner {
	if sub != "" {
		opts = append(opts, Sub(sub))
	}
	if dead {
		opts = append(opts, Dead())
	}
	ctx, cancel := context.WithCancel(context.Background())
	rn := &runner{sub: sub, dead: dead, op: r.op, cancel: cancel, ended: make(chan struct{})}
	q := r.q
	go func() {
		defer close(rn.ended)
		rn.err = q.Consume(ctx, h, opts...)
	}()
	r.running = append(r.running, rn)
	return rn
}

// startConsume starts a Consume of a subscription, of its dead messages in
// one of five, unless 4 run.
func (r *randomRun) startConsume() {
	if len(r.running) >= 4 {
		return
	}
	subs := r.current()
	sub := subs[r.rng.IntN(len(subs))]
	dead := r.rng.IntN(5) == 0
	r.start(sub, dead, r.handler(sub, dead), Workers(1+r.rng.IntN(4)), MaxAttempts(3), MaxRun(100*time.Millisecond), r.timing())
}

// stop stops a Consume and checks what it returned.
func (r *randomRun) stop(rn *runner) {
	rn.cancel()
	select {
	case <-rn.ended:
	case <-time.After(15 * time.Second):
		r.t.Fatalf("op %d: a Consume of %q did not return 15s after its context ended", r.op, rn.sub)
	}
	r.ended(rn)
}

// ended checks the error of a Consume that returned: one the docs give.
func (r *randomRun) ended(rn *runner) {
	r.running = slices.DeleteFunc(r.running, func(x *runner) bool { return x == rn })
	// Consume reads the subscriptions as it starts, in its goroutine: the
	// operations after the one that started it may have changed them.
	changed := func(ops []int) bool { return slices.ContainsFunc(ops, func(op int) bool { return op >= rn.op }) }
	var firsts []int
	for _, d := range r.firsts {
		firsts = append(firsts, d.op)
	}
	switch err := rn.err; {
	case err == nil,
		errors.Is(err, errRemoved),
		strings.Contains(err.Error(), "database is closed"),
		strings.Contains(err.Error(), "ran past MaxRun (100ms) and does not return"),
		rn.sub != "" && strings.Contains(err.Error(), "has no subscription") && changed(r.unsubs[rn.sub]),
		rn.sub == "" && strings.Contains(err.Error(), "has named subscriptions") && changed(firsts):
	default:
		r.t.Errorf("op %d: a Consume of %q returned %v", r.op, rn.sub, err)
	}
}

func (r *randomRun) stopConsume() {
	if len(r.running) > 0 {
		r.stop(r.running[r.rng.IntN(len(r.running))])
	}
}

// reap takes note of the Consumes that returned by themselves.
func (r *randomRun) reap() {
	for _, rn := range slices.Clone(r.running) {
		select {
		case <-rn.ended:
			r.ended(rn)
		default:
		}
	}
}

// declare declares one or two subscriptions, of five names.
func (r *randomRun) declare() {
	var names []string
	for range 1 + r.rng.IntN(2) {
		if s := string(rune('a' + r.rng.IntN(5))); !slices.Contains(names, s) {
			names = append(names, s)
		}
	}
	if _, err := New(r.t.Context(), r.db, "jobs", append(slices.Clone(r.newOpts), Subscriptions(names...))...); err != nil {
		r.t.Fatalf("op %d: New with %v: %v", r.op, names, err)
	}
	if len(r.subs) == 0 {
		r.firsts = append(r.firsts, declared{r.op, names})
	}
	for _, s := range names {
		if !slices.Contains(r.subs, s) {
			r.subs = append(r.subs, s)
		}
	}
	slices.Sort(r.subs)
}

func (r *randomRun) unsubscribe() {
	if len(r.subs) == 0 {
		return
	}
	name := r.subs[r.rng.IntN(len(r.subs))]
	if err := r.q.Unsubscribe(r.t.Context(), name); err != nil {
		r.t.Fatalf("op %d: Unsubscribe(%q): %v", r.op, name, err)
	}
	r.subs = slices.DeleteFunc(r.subs, func(s string) bool { return s == name })
	r.unsubs[name] = append(r.unsubs[name], r.op)
}

// someDead lists up to 10 dead messages of a subscription, and picks some.
func (r *randomRun) someDead() (sub string, picked []DeadMessage) {
	subs := r.current()
	sub = subs[r.rng.IntN(len(subs))]
	var opts []DeadOption
	if sub != "" {
		opts = append(opts, Sub(sub))
	}
	dead, err := r.q.Dead(r.t.Context(), 10, opts...)
	if err != nil {
		r.t.Fatalf("op %d: Dead: %v", r.op, err)
	}
	for _, d := range dead {
		if r.rng.IntN(2) == 0 {
			picked = append(picked, d)
		}
	}
	return sub, picked
}

func ids(dead []DeadMessage) []int64 {
	var out []int64
	for _, d := range dead {
		out = append(out, d.ID)
	}
	return out
}

func (r *randomRun) requeue() {
	if _, dead := r.someDead(); len(dead) > 0 {
		if _, err := r.q.Requeue(r.t.Context(), ids(dead)...); err != nil {
			r.t.Fatalf("op %d: Requeue: %v", r.op, err)
		}
	}
}

func (r *randomRun) delete() {
	sub, dead := r.someDead()
	if len(dead) == 0 {
		return
	}
	if _, err := r.q.Delete(r.t.Context(), ids(dead)...); err != nil {
		r.t.Fatalf("op %d: Delete: %v", r.op, err)
	}
	r.mu.Lock()
	for _, d := range dead {
		r.deleted[pair{string(d.Body), sub}] = true
	}
	r.mu.Unlock()
}

// reopen closes the database under the Consumes, and opens it again.
func (r *randomRun) reopen() {
	if err := r.db.Close(); err != nil {
		r.t.Fatal(err)
	}
	for _, rn := range slices.Clone(r.running) {
		select {
		case <-rn.ended:
		case <-time.After(15 * time.Second):
			r.t.Fatalf("op %d: a Consume of %q did not return 15s after the database closed", r.op, rn.sub)
		}
		r.ended(rn)
	}
	r.open()
}

// drain stops the Consumes, and handles what is left with handlers that
// succeed, until no message waits or is held.
func (r *randomRun) drain() {
	for _, rn := range slices.Clone(r.running) {
		r.stop(rn)
	}
	for _, sub := range r.current() {
		r.start(sub, false, func(ctx context.Context, m *Message) error {
			r.mu.Lock()
			r.seen[string(m.Body)] = true
			r.handled[pair{string(m.Body), sub}] = true
			r.mu.Unlock()
			return nil
		}, Workers(8), r.timing())
	}
	// Also the messages of the default subscription that cleanup is still
	// to hand to the named ones.
	left := `SELECT count(*) FROM ` + defaultTable + ` WHERE queue = 'jobs' AND (state IN (0, 1) OR sub = '' AND state IN (3, 4) AND EXISTS (SELECT 1 FROM ` + defaultTable + `_subs WHERE queue = 'jobs'))`
	end := time.Now().Add(time.Minute)
	for count(r.t, r.db, left) > 0 {
		if time.Now().After(end) {
			r.t.Fatalf("%d messages still wait or are held a minute after the end", count(r.t, r.db, left))
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, rn := range slices.Clone(r.running) {
		r.stop(rn)
	}
}

// check checks the end of each message published, and that the others
// never came.
func (r *randomRun) check() {
	t := r.t
	// A handler that ignored its context may still run.
	r.mu.Lock()
	defer r.mu.Unlock()
	rows, err := r.db.Query(`SELECT sub, state, CAST(body AS TEXT), dead_at IS NOT NULL FROM ` + defaultTable + ` WHERE queue = 'jobs'`)
	if err != nil {
		t.Fatal(err)
	}
	dead := map[pair]int{}
	for rows.Next() {
		var sub, body string
		var state int
		var isDead bool
		if err := rows.Scan(&sub, &state, &body, &isDead); err != nil {
			t.Fatal(err)
		}
		switch {
		case isDead:
			dead[pair{body, sub}]++
		case state != stateDone:
			t.Errorf("%s of %q is in state %d at the end", body, sub, state)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for p, n := range dead {
		if n > 1 {
			t.Errorf("%s is dead %d times in %q", p.body, n, p.sub)
		}
		if r.deleted[p] {
			t.Errorf("%s of %q was deleted and is dead", p.body, p.sub)
		}
	}
	// unsubscribed says whether sub was removed after operation op.
	unsubscribed := func(sub string, op int) bool {
		for _, at := range r.unsubs[sub] {
			if at > op {
				return true
			}
		}
		return false
	}
	// ended says whether the message has an end in sub, which it got at
	// operation op: handled, dead, or removed.
	ended := func(body, sub string, op int) bool {
		p := pair{body, sub}
		return r.handled[p] || dead[p] > 0 || r.deadHandled[p] || r.deleted[p] || sub != "" && unsubscribed(sub, op)
	}
	for body, m := range r.msgs {
		for _, sub := range m.subs {
			if sub != "" {
				if !ended(body, sub, m.op) {
					t.Errorf("%s, published at op %d to %q, is gone: not handled, dead or removed", body, m.op, sub)
				}
				continue
			}
			// A message of the default subscription not handled by the next
			// New that gave the queue named subscriptions went to each of
			// those.
			if ended(body, "", m.op) {
				continue
			}
			i := slices.IndexFunc(r.firsts, func(d declared) bool { return d.op > m.op })
			if i < 0 {
				t.Errorf("%s, published at op %d to the default subscription, is gone: not handled, dead or removed", body, m.op)
				continue
			}
			d := r.firsts[i]
			for _, s := range d.subs {
				if !ended(body, s, d.op) {
					t.Errorf("%s, published at op %d to the default subscription and handed to %q at op %d, is gone", body, m.op, s, d.op)
				}
			}
		}
	}
	for body, why := range r.ghosts {
		if r.seen[body] {
			t.Errorf("%s was %s and a handler got it", body, why)
		}
		for p := range dead {
			if p.body == body {
				t.Errorf("%s was %s and is dead in %q", body, why, p.sub)
			}
		}
	}
	there := map[string]bool{}
	for _, b := range column(t, r.db, `SELECT body FROM orders`) {
		there[b] = true
	}
	for body, want := range r.orders {
		if there[body] != want {
			t.Errorf("the row of orders of %s: there %v, want %v", body, there[body], want)
		}
	}
	removed := 0
	for _, ops := range r.unsubs {
		removed += len(ops)
	}
	t.Logf("%d operations: %d messages, %d left out, %d handled, %d dead, %d dead handled, %d deleted, %d subscriptions removed, %d first declarations",
		r.op-1, len(r.msgs), len(r.ghosts), len(r.handled), len(dead), len(r.deadHandled), len(r.deleted), removed, len(r.firsts))
}
