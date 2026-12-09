// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package watcher hands the changes of a table of a SQLite database opened
// with github.com/liustack/sqlite to a function of the program: each row
// inserted, updated or deleted, by any writer, this process, another one or
// the sqlite3 shell.
//
//	w, err := watcher.New(ctx, db, "orders")
//	err = w.Run(ctx, func(ctx context.Context, c *watcher.Change) error {
//		return index(ctx, c.Op, c.New, c.Old) // nil: handled, an error: again later
//	})
//
// New puts triggers on the table, which write each change in the same
// statement as the row: a change is there once its write commits, and
// never when it does not. The changes wait in the database until a Run
// hands them to its handler, also those of writes made while no Run runs,
// until Stop. A change may be handed out more than once, and in no set
// order.
package watcher

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/queuewatch"
	"github.com/liustack/sqlite/queue"
)

// config is what New is given. The record of the table keeps it as JSON,
// so that Run makes the triggers of the last New again.
type config struct {
	Ops      []Op
	UpdateOf []string
	When     string
	Columns  []string
}

// recordConfig is a config as the record keeps it, with the Ops by name.
type recordConfig struct {
	Ops      []string `json:"ops"`
	UpdateOf []string `json:"update_of,omitempty"`
	When     string   `json:"when,omitempty"`
	Columns  []string `json:"columns,omitempty"`
}

// encode gives the options as the record keeps them.
func (c *config) encode() ([]byte, error) {
	r := recordConfig{UpdateOf: c.UpdateOf, When: c.When, Columns: c.Columns}
	for _, op := range c.Ops {
		r.Ops = append(r.Ops, op.String())
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(r); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

// decode reads the options as the record keeps them.
func (c *config) decode(b []byte) error {
	var r recordConfig
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*c = config{UpdateOf: r.UpdateOf, When: r.When, Columns: r.Columns}
	for _, s := range r.Ops {
		op, ok := ops[s]
		if !ok {
			return fmt.Errorf("no op %q", s)
		}
		c.Ops = append(c.Ops, op)
	}
	return nil
}

func (c *config) equal(o *config) bool {
	return slices.Equal(c.Ops, o.Ops) && slices.Equal(c.UpdateOf, o.UpdateOf) && c.When == o.When && slices.Equal(c.Columns, o.Columns)
}

// Option is an option of New.
type Option func(*config)

// On watches the table for these writes only: Insert, Update or Delete. If
// not given, all three.
func On(ops ...Op) Option { return func(c *config) { c.Ops = append(c.Ops, ops...) } }

// UpdateOf watches an UPDATE only when it sets one of these columns, as
// UPDATE OF does in a trigger: also when it sets it to the value it had.
func UpdateOf(columns ...string) Option {
	return func(c *config) { c.UpdateOf = append(c.UpdateOf, columns...) }
}

// When watches a write only when cond holds: an SQL expression of the WHEN
// of a trigger, which may name the row as NEW (INSERT and UPDATE) and OLD
// (UPDATE and DELETE). It may call SQLite's own functions only: another
// program that writes the table has no function of this one. An error in
// it fails New.
func When(cond string) Option { return func(c *config) { c.When = cond } }

// Columns adds columns to those each change carries in New and Old, which
// are the columns of the primary key if not given.
func Columns(columns ...string) Option {
	return func(c *config) { c.Columns = append(c.Columns, columns...) }
}

// Watcher is a table watched, as New gave it.
type Watcher struct {
	db    *sql.DB
	table string // as New was given it
	low   string
	q     *queue.Queue
	// gen is that of the record New found or made: another is a record made
	// after a Stop, and the table is no longer watched for this Watcher.
	gen int64
}

// ErrStopped is what Run returns once Stop stopped watching its table, in
// this process or another.
var ErrStopped = errors.New("watcher: the table is no longer watched: Stop was called")

// ErrChangesLost is under the error OnError gets when changes of the table
// may be lost: its triggers were gone for a while, as when a migration
// dropped the table and made it again, or dead changes expired 30 days after
// they died. What keeps a copy of the table in step should build it again
// from the table.
var ErrChangesLost = errors.New("watcher: changes of the table may be lost")

// New watches the table of the database db, which must be a database file
// opened with github.com/liustack/sqlite: it puts triggers on the table,
// and returns once they are in place, so that each write that commits after
// New returned has its change. From then on the changes wait in the
// database for Run, until Stop, also while no process runs Run.
//
// The table must be a table of the main database with a declared primary
// key, which each change carries. New with other options changes the
// triggers in place, and the last New of the table wins: give all
// processes the same options, from the same code. New with the options the
// triggers have writes nothing.
//
// When the triggers are gone while the table is watched, as after a
// migration that dropped the table and made it again, New makes them
// again. The database keeps when they were found gone (TableStats.MissedAt)
// until a Run with OnError, in any process, tells it that the changes made
// in between were not seen (ErrChangesLost).
func New(ctx context.Context, db *sql.DB, table string, opts ...Option) (*Watcher, error) {
	var cfg config
	for _, o := range opts {
		o(&cfg)
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if table == "" {
		return nil, errors.New("watcher: New with no table")
	}
	w := &Watcher{db: db, table: table, low: lower(table)}
	for try := 0; ; try++ {
		err := w.install(ctx, cfg)
		var st *stoppingError
		switch {
		case err == nil:
			return w, nil
		case !errors.As(err, &st) || try == 1:
			return nil, err
		}
		// What a Stop left: its changes are not this New's.
		if err := finishStop(ctx, db, w.low, st.last); err != nil {
			return nil, fmt.Errorf("watcher: New(%q): ending a Stop: %w", table, err)
		}
	}
}

// stoppingError is the error of a table Stop did not end.
type stoppingError struct{ last int64 }

func (e *stoppingError) Error() string { return "watcher: the table is stopping" }

// install does the work of New with cfg.
func (w *Watcher) install(ctx context.Context, cfg config) error {
	db, table := w.db, w.table
	s, err := loadState(ctx, db, w.low, table)
	if err != nil {
		return err
	}
	if s.rec != nil && s.rec.stopping.Valid {
		return &stoppingError{s.rec.stopping.Int64}
	}
	if s.tbl == nil {
		return w.gone(ctx, s)
	}
	if err := cfg.resolve(s.tbl); err != nil {
		return err
	}
	want, err := wanted(w.low, s.tbl, &cfg)
	if err != nil {
		return err
	}
	// Before the triggers: they write to the table of the queues.
	if w.q, err = openQueue(ctx, db, w.low); err != nil {
		return err
	}
	if s.matches(want, &cfg) {
		w.gen = s.rec.gen
		return nil
	}
	if len(s.missing(w.low)) > 0 {
		if err := noteMissed(ctx, db, w.low); err != nil {
			return err
		}
	}
	err = w.write(ctx, func(tx *sql.Tx, s *state) error {
		switch {
		case s.rec != nil && s.rec.stopping.Valid:
			return &stoppingError{s.rec.stopping.Int64}
		case s.tbl == nil:
			return errNoTable
		}
		if err := cfg.resolve(s.tbl); err != nil {
			return err
		}
		if err := install(ctx, tx, w.low, s, &cfg, false); err != nil {
			return err
		}
		rec, err := readRecord(ctx, tx, w.low)
		if err != nil {
			return err
		}
		w.gen = rec.gen
		return nil
	})
	if errors.Is(err, errNoTable) {
		s, err = loadState(ctx, db, w.low, table)
		if err == nil {
			err = w.gone(ctx, s)
		}
	}
	if err != nil {
		return err
	}
	return nil
}

// normalize checks the options and puts them in one order.
func (c *config) normalize() error {
	if len(c.Ops) == 0 {
		c.Ops = []Op{Insert, Update, Delete}
	}
	for _, op := range c.Ops {
		if op < Insert || op > Delete {
			return fmt.Errorf("watcher: On(%v): want Insert, Update or Delete", op)
		}
	}
	slices.Sort(c.Ops)
	c.Ops = slices.Compact(c.Ops)
	if len(c.UpdateOf) > 0 && !slices.Contains(c.Ops, Update) {
		return errors.New("watcher: UpdateOf without Update in On")
	}
	for _, s := range append(slices.Clone(c.UpdateOf), c.Columns...) {
		if s == "" {
			return errors.New("watcher: a column with no name")
		}
	}
	if strings.TrimSpace(c.When) == "" {
		c.When = ""
	}
	return nil
}

// resolve names the columns of the options as t has them, each once:
// UpdateOf, and Columns but for those of the primary key, which each change
// carries anyway. So the same options in other words are the same.
func (c *config) resolve(t *table) error {
	of, err := updateOf(t, c)
	if err != nil {
		return err
	}
	cols, err := columns(t, c)
	if err != nil {
		return err
	}
	c.UpdateOf, c.Columns = of, cols[len(t.key):]
	if len(c.Columns) == 0 {
		c.Columns = nil
	}
	return nil
}

// gapError is the error of the triggers of the table found gone at at.
func (w *Watcher) gapError(at time.Time) error {
	return fmt.Errorf("%w: table %q lost its triggers while it was watched, as when a migration drops the table and makes it again, and they were found gone at %s: they are made again, and the writes made without them have no change",
		ErrChangesLost, w.table, at.Format(time.RFC3339))
}

// gone gives the error of a table that is not there, s being how it
// stands. The triggers named for it on another table, which was renamed
// from it, are dropped: they would write changes of that table under this
// name, for ever.
func (w *Watcher) gone(ctx context.Context, s *state) error {
	if len(s.elsewhere(w.low)) == 0 {
		return &tableError{fmt.Sprintf("watcher: table %q: %v in the main database", w.table, errNoTable)}
	}
	var to []string
	err := w.write(ctx, func(tx *sql.Tx, s *state) error {
		to = s.elsewhere(w.low)
		for _, t := range s.trigs {
			if slices.Contains(triggerNames(w.low), t.name) && lower(t.table) != w.low {
				if _, err := tx.ExecContext(ctx, `DROP TRIGGER main.`+ident(t.name)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(to) == 0 {
		return &tableError{fmt.Sprintf("watcher: table %q: %v in the main database", w.table, errNoTable)}
	}
	return renamedError(w.table, to)
}

// write runs f in a transaction that holds the write lock, with how the
// table stands then, and commits.
func (w *Watcher) write(ctx context.Context, f func(tx *sql.Tx, s *state) error) error {
	tx, err := begin(ctx, w.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, w.low, w.table)
	if err != nil {
		return err
	}
	if err := f(tx, s); err != nil {
		return err
	}
	return tx.Commit()
}

// openQueue gives the queue of the table whose name in lower case is low,
// and makes the tables of the queues when they are not there.
func openQueue(ctx context.Context, db *sql.DB, low string) (*queue.Queue, error) {
	opt := queuewatch.Option(queuewatch.Config{
		Expired: func(ctx context.Context, tx *sql.Tx, n int64) error {
			_, err := tx.ExecContext(ctx, `UPDATE main.`+recordTable+` SET expired = expired + ?2 WHERE name = ?1`, low, n)
			return err
		},
		DeadFor: deadFor,
	}).(queue.Option)
	q, err := queue.New(ctx, db, queueName(low), opt)
	if err != nil {
		return nil, fmt.Errorf("watcher: %w", err)
	}
	return q, nil
}

// deadFor is how long a dead change is kept, 30 days when 0. Tests make it
// short.
var deadFor time.Duration

// checkEvery is how often Run checks the triggers of its table. Tests make
// it short.
var checkEvery = time.Minute

type runConfig struct {
	workers, maxAttempts int
	maxRun               time.Duration
	onError              func(error)
}

// RunOption is an option of Run.
type RunOption func(*runConfig)

// Workers is how many changes Run handles at once, each in a goroutine of
// its own: 10 if not given.
func Workers(n int) RunOption { return func(c *runConfig) { c.workers = n } }

// MaxAttempts is how many times a change may be handed out: 20 if not
// given. A change handed out that many times and not handled is dead (Dead).
func MaxAttempts(n int) RunOption { return func(c *runConfig) { c.maxAttempts = n } }

// MaxRun is how long a handler may run: 30 minutes if not given. Then its
// context is cancelled, and the change may be handed out again.
func MaxRun(d time.Duration) RunOption { return func(c *runConfig) { c.maxRun = d } }

// OnError gets the errors Run goes on after: those of the database, of the
// handlers (*queue.MessageError, *queue.PanicError and the others of
// queue.OnError), and changes that may be lost (ErrChangesLost). It is
// called from one goroutine at a time.
func OnError(f func(error)) RunOption { return func(c *runConfig) { c.onError = f } }

// RetryIn, returned by a handler, hands the change out again after d, and
// this attempt does not count.
func RetryIn(d time.Duration) error { return queue.RetryIn(d) }

// NoRetry, returned by a handler, makes the change dead now with err as its
// error, however many attempts it has left.
func NoRetry(err error) error { return queue.NoRetry(err) }

// Run hands the changes of the table to h until ctx ends: up to Workers at
// once, each in a goroutine of its own, in no set order. When h returns
// nil, the change is handled. When h returns an error or panics, the change
// comes again after n⁴ seconds, n the number of times it was handed out, and
// at most 24 hours. A change handed out MaxAttempts times and not handled
// is dead: Dead lists it, and it is deleted 30 days after it died. RetryIn
// and NoRetry, returned by h, say otherwise.
//
// A change may be handled more than once, as when the process dies after h
// did its work: write h so that a second run does no harm, with Change.ID
// as a key. Several processes may run Run on one table: each change goes
// to one of them at a time.
//
// Run checks the triggers of the table as it starts and each minute. When
// they are gone while the table is watched, it makes them again and tells
// OnError (ErrChangesLost). It returns:
//
//   - ctx.Err(), once ctx ended, after the handlers had their time, as
//     queue.Queue.Consume does.
//   - ErrStopped, once Stop stopped watching the table.
//   - An error once the table is not there, or may have been renamed.
//   - An error at once, when its options are wrong.
//   - The error of database/sql, once the program closed the database.
//
// Other errors go to OnError, and Run goes on.
func (w *Watcher) Run(ctx context.Context, h func(context.Context, *Change) error, opts ...RunOption) error {
	cfg := runConfig{workers: 10, maxAttempts: 20, maxRun: 30 * time.Minute}
	for _, o := range opts {
		o(&cfg)
	}
	switch {
	case h == nil:
		return errors.New("watcher: Run with no handler")
	case cfg.workers < 1:
		return fmt.Errorf("watcher: Workers(%d): want 1 or more", cfg.workers)
	case cfg.maxAttempts < 1:
		return fmt.Errorf("watcher: MaxAttempts(%d): want 1 or more", cfg.maxAttempts)
	case cfg.maxRun <= 0:
		return fmt.Errorf("watcher: MaxRun(%v): want more than 0", cfg.maxRun)
	}
	r := &runner{w: w, report: &reporter{f: cfg.onError}}
	if err := r.round(ctx); err != nil {
		return err
	}
	qopts := []queue.ConsumeOption{queue.OnError(r.report.send), queue.Workers(cfg.workers), queue.MaxAttempts(cfg.maxAttempts), queue.MaxRun(cfg.maxRun)}
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	consumed := make(chan error, 1)
	go func() {
		consumed <- w.q.Consume(cctx, func(ctx context.Context, m *queue.Message) error {
			c, err := changeOfMessage(m)
			if err != nil {
				return queue.NoRetry(err)
			}
			return h(ctx, c)
		}, qopts...)
	}()
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case err := <-consumed:
			if cause := context.Cause(cctx); ctx.Err() == nil && cause != nil && fatal(cause) {
				return cause
			}
			return err
		case <-t.C:
			if err := r.round(ctx); err != nil {
				cancel(err)
			}
		}
	}
}

// fatal says whether Run stops for err: the table is no longer watched, or
// not there.
func fatal(err error) bool {
	var te *tableError
	return errors.Is(err, ErrStopped) || errors.As(err, &te)
}

// runner is a Run as it runs.
type runner struct {
	w      *Watcher
	report *reporter
	// expired is how many dead changes of the table expired, as Run last
	// read it, once counted.
	expired int64
	counted bool
}

// round checks the triggers of the table, and tells OnError of the dead
// changes that expired since the last round. It gives an error when Run
// is to stop, and sends the others to OnError.
func (r *runner) round(ctx context.Context) error {
	rec, err := r.check(ctx)
	switch {
	case ctx.Err() != nil:
		return nil // Consume ends with it
	case err != nil && fatal(err):
		return err
	case err != nil:
		r.report.send(err)
		return nil
	}
	if !rec.missedAt.IsZero() && r.report.f != nil {
		// Told once: the Run that told it clears it, unless the
		// triggers were found gone again since.
		r.report.send(r.w.gapError(rec.missedAt))
		if _, err := r.w.db.ExecContext(ctx, `UPDATE main.`+recordTable+` SET missed_at = NULL WHERE name = ?1 AND missed_at = ?2`, r.w.low, rec.missedAt.UnixMilli()); err != nil && ctx.Err() == nil {
			r.report.send(err)
		}
	}
	if !r.counted {
		r.expired, r.counted = rec.expired, true
		return nil
	}
	if n := rec.expired - r.expired; n > 0 {
		r.report.send(fmt.Errorf("%w: table %q: %d dead changes expired 30 days after they died, and were deleted", ErrChangesLost, r.w.table, n))
	}
	r.expired = rec.expired
	return nil
}

// check checks that the table is watched, and that it has the triggers of
// its record. When they are gone, it makes them again, and tells OnError
// that changes may be lost. It gives the record.
func (r *runner) check(ctx context.Context) (*record, error) {
	w := r.w
	s, err := loadState(ctx, w.db, w.low, w.table)
	if err != nil {
		return nil, err
	}
	switch {
	case !w.mine(s.rec):
		return nil, fmt.Errorf("%w (table %q)", ErrStopped, w.table)
	case s.tbl == nil:
		return nil, w.gone(ctx, s)
	}
	want, err := wanted(w.low, s.tbl, &s.rec.cfg)
	if err != nil {
		return nil, err
	}
	if s.matches(want, &s.rec.cfg) {
		return s.rec, nil
	}
	if len(s.missing(w.low)) > 0 {
		// Kept before the triggers are made again, which may fail, so
		// that the gap is told however that ends.
		if err := noteMissed(ctx, w.db, w.low); err != nil {
			return nil, err
		}
	}
	err = w.write(ctx, func(tx *sql.Tx, s *state) error {
		switch {
		case !w.mine(s.rec):
			return fmt.Errorf("%w (table %q)", ErrStopped, w.table)
		case s.tbl == nil:
			return errNoTable
		}
		return install(ctx, tx, w.low, s, &s.rec.cfg, true)
	})
	if errors.Is(err, errNoTable) {
		if s, err = loadState(ctx, w.db, w.low, w.table); err == nil {
			err = w.gone(ctx, s)
		}
	}
	if err != nil {
		return nil, err
	}
	rec, err := readRecord(ctx, w.db, w.low)
	if err == nil && !w.mine(rec) {
		err = fmt.Errorf("%w (table %q)", ErrStopped, w.table)
	}
	return rec, err
}

// mine says whether rec is the record of the table that New of w found
// or made, and not stopping: else Stop was called since.
func (w *Watcher) mine(rec *record) bool {
	return rec != nil && !rec.stopping.Valid && rec.gen == w.gen
}

// A reporter hands errors to OnError, from one goroutine at a time.
type reporter struct {
	mu sync.Mutex
	f  func(error)
}

func (r *reporter) send(err error) {
	if r.f == nil || err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.f(err)
}
