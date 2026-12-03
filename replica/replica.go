// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package replica keeps a copy of a SQLite database of the driver in S3
// (AWS S3, Cloudflare R2, MinIO and the other stores that speak its API),
// about a second behind, and brings it back.
//
//	db, err := sqlite.Open("app.db")
//	if err != nil {
//		return err
//	}
//	defer db.Close()
//	if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
//		return err
//	}
//
// Call Start right after opening the database, before the program writes
// to it. On a machine where the database is new, Start restores the
// replica into it first. Each commit reaches the store about a second later,
// writes never wait for it, and db.Close uploads what is left.
//
// The replica is laid out as Litestream lays it out, so `litestream
// restore` reads it too.
//
// # One replicator per replica
//
// A replica must have one process writing to it. On one machine this is
// enforced: Start fails while another process replicates the database.
// Across machines it is the program's job. S3 has no way to let only the
// owner of a lease write, so no replicator can enforce it there, Litestream
// included. What Start and the uploads do find is a second replicator in
// normal running and after an outage: they stop it with ErrConflict. In
// some races they do not, such as when the old machine still runs while a
// new one takes over. Two histories may then end up in the replica: a
// restore checks every checksum, so it never builds a mix of the two, but
// it may fail or bring back the old machine's history. When a database
// moves to another machine, stop the old program before the new one
// starts.
//
// # Restoring to a time
//
// At picks files by the time in their headers, which comes from the clock
// of the machine that staged them. Restore checks the first file it leaves
// out of each level and trusts the times of the rest, as litestream restore
// does. If that clock went back, a restore to a time may give a state a
// little before or after it. A restore to a TXID or to the latest state
// does not use the times.
package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/replica/internal/capture"
	"github.com/liustack/sqlite/replica/internal/s3"
)

// Credentials are the keys requests are signed with. Printing them never
// shows the secret or the session token.
type Credentials = s3.Credentials

// A CredentialsProvider gives the credentials of each request, such as the
// AWS SDK's provider of an instance role, wrapped.
type CredentialsProvider = s3.CredentialsProvider

// StaticCredentials gives the same credentials to every request.
func StaticCredentials(c Credentials) CredentialsProvider { return s3.Static(c) }

// Store says where a replica is and how to reach it.
type Store struct {
	// URL is s3://bucket/path, one path for each database. Query parameters:
	// endpoint, the scheme and host of the store (default
	// https://s3.<region>.amazonaws.com), and region (default AWS_REGION,
	// else us-east-1). R2 takes region=auto.
	URL string
	// Credentials sign the requests. nil reads AWS_ACCESS_KEY_ID,
	// AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN.
	Credentials CredentialsProvider
	// AllowHTTP takes an http:// endpoint on a host other than this machine,
	// such as MinIO in another container. http:// on localhost, 127.0.0.1
	// or ::1 needs no AllowHTTP.
	AllowHTTP bool
}

// An Option changes how Start replicates.
type Option func(*options)

type options struct {
	syncInterval time.Duration
	retention    time.Duration
	stagingLimit int64
	logger       *slog.Logger
	singleWriter bool

	schedule         func(*schedule) // set by tests: changes the schedule
	checkpointFrames uint32          // set by tests: capture.Options.CheckpointFrames
	manual           bool            // set by tests: nothing runs in the background, only Sync and Close upload
	onError          func(error)     // set by tests: gets each error of the background as it is logged
	restoredHook     func()          // set by tests: runs once Start restored the replica beside the database
}

// SyncInterval is the most time between a commit and its copy into the
// staging folder beside the database. Default 1s. Longer is fewer uploads
// and a longer window of writes a lost machine takes with it.
func SyncInterval(d time.Duration) Option { return func(o *options) { o.syncInterval = d } }

// Retention is how far back Restore can go at least. A snapshot of the
// database is uploaded every Retention or every day, the more often.
// Default 24h.
func Retention(d time.Duration) Option { return func(o *options) { o.retention = d } }

// StagingLimit is the most bytes of changes staged and not uploaded, such
// as while the store is down. Past it, staging stops and checkpoints go
// on, so the WAL stays bounded and writes never wait. Once the store is
// back, a full copy of the database follows what was staged: the changes in
// between have no point of their own to restore to. The last full copy,
// which staging goes on from, is not counted: the staging folder may hold
// one database more. Default 1 GiB.
func StagingLimit(bytes int64) Option { return func(o *options) { o.stagingLimit = bytes } }

// Logger gets what replication does on its own (a restore, a full copy)
// and the errors of its work in the background. Default slog.Default().
func Logger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// SingleWriter says the program makes sure only one process replicates to
// the replica, so Start does not check that the store refuses a second
// write of a key. Without it, such a store fails with
// ErrNoConditionalWrites.
func SingleWriter() Option { return func(o *options) { o.singleWriter = true } }

// A Point is a state of the database in the replica.
type Point struct {
	// TXID numbers the state: each copy into staging takes the next one
	// and holds every commit since the one before.
	TXID uint64
	// Time is when the state was staged, by the clock of the machine that
	// staged it.
	Time time.Time
}

// A State is where replication of a database is, as Status gives it.
type State struct {
	// Latest is the newest state in the replica.
	Latest Point
	// Lag is how long the oldest staged commit not in the replica yet has
	// waited, 0 when there is none. Commits of the last SyncInterval are
	// not staged yet and not counted.
	Lag time.Duration
	// Pending is the bytes staged and not in the replica yet.
	Pending int64
	// Err is what keeps the replica behind, nil when nothing does: the
	// error of the last upload, under ErrStagingFull while staging is
	// stopped, under ErrConflict once uploads stopped for good.
	Err error
}

// ErrStagingFull is under Status.Err, and logged, while staging is
// stopped at StagingLimit.
var ErrStagingFull = errors.New("replica: staging stopped at StagingLimit")

// ErrDiverged is under the error of Start when the database holds data the
// replica does not lead to: another machine wrote to the replica, or the
// database was replaced by hand. It is also the error of the Start after a
// Restore to an earlier state, when the replica moved on since the restore.
var ErrDiverged = errors.New("replica: the database and the replica went apart")

// A replicator copies one database file to S3.
type replicator struct {
	opt    options
	store  Store
	log    *slog.Logger
	client *s3.Client
	path   string // of the replica in the bucket
	name   string // the database, as SQLite names it
	file   os.FileInfo
	c      *capture.Capturer

	// What start found and did, for its log.
	end       remoteEnd // where the replica ended, or ends once the staged files it uploads are in
	restored  *restored
	rolled    bool // it uploads the database restored to an earlier state
	dropMark  bool // the mark of a restore is done with once start succeeds
	dropFill  bool // the mark of a copy into the database is done with once start succeeds
	unbind    func()
	db        *sql.DB
	closeOnce sync.Once
	closeErr  error

	// stop is done once Close starts. It ends run and the Syncs.
	stop   context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when run returns
	closed bool          // under busy: Close has uploaded, nothing more goes

	// busy holds a value while the replicator works on the replica: one
	// upload, compaction or deletion at a time.
	busy  chan struct{}
	files []remoteFile // the files of the replica, in key order, under busy
	sched schedule
	// A snapshot taken and not uploaded yet, under busy.
	snap     string
	snapTXID ltx.TXID
	// Under busy: the last TXID of a file of the replica this replicator
	// knows of, and when it last saw that the replica ends there.
	top     ltx.TXID
	checked time.Time

	mu     sync.Mutex
	status State
}

// closeTime is how long db.Close takes at most to end replication: to
// stage what is left, checkpoint and upload. Tests shorten it.
var closeTime = 10 * time.Second

// The replicators that run, by database.
var running struct {
	sync.Mutex
	dbs map[*sql.DB]*replicator
}

// Start replicates the database file of db to store until db.Close. db
// comes from sqlite.Open, or from sql.Open("sqlite", ...): db.Close ends
// replication either way.
//
// Call it before the program writes to the database: Start fails when a
// statement of this process wrote to the file through the driver while it
// was not replicated, since the process first opened it (through any
// sql.DB, also one closed since), so that a program that writes first fails
// the first time it runs, and not on the day a new machine has to restore.
// A PRAGMA of the DSN is no such write, and a write through another
// database's connection that attached the file (ATTACH) is not seen. The
// database must be in WAL mode.
//
// When the database holds nothing (no table, no page but the first) and the
// replica holds a database, Start restores the latest state of the replica
// into db, checking every file as Restore does. When the replica is empty
// too, it starts the replica from the database. When the database holds
// data and the replica does not lead to it (another machine wrote to the
// replica, or the database was replaced by hand), Start fails with
// ErrDiverged.
//
// Start fails when the store cannot be reached, when another process
// replicates the file, and for a database in memory or read only. ctx
// bounds the requests, the restore and the wait for the write lock.
func Start(ctx context.Context, db *sql.DB, store Store, opts ...Option) error {
	_, err := start(ctx, db, store, false, opts)
	return err
}

// Replace starts replicating db as Start does, with the database as the
// replica's next state whatever the replica ends with: for a database put
// in place by hand (imported, repaired), where Start fails with
// ErrDiverged. It uploads a full copy. The states before stay in the replica
// for Retention. Where the replica leads to the database already, and for
// a database that holds nothing, it is Start.
func Replace(ctx context.Context, db *sql.DB, store Store, opts ...Option) error {
	_, err := start(ctx, db, store, true, opts)
	return err
}

func start(ctx context.Context, db *sql.DB, store Store, replace bool, opts []Option) (*replicator, error) {
	o := options{syncInterval: time.Second, retention: 24 * time.Hour, stagingLimit: 1 << 30}
	for _, opt := range opts {
		opt(&o)
	}
	if o.syncInterval <= 0 || o.retention <= 0 || o.stagingLimit <= 0 {
		return nil, errors.New("replica: SyncInterval, Retention and StagingLimit take a value above 0")
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	client, path, err := store.client()
	if err != nil {
		return nil, err
	}
	running.Lock()
	_, twice := running.dbs[db]
	running.Unlock()
	if twice {
		return nil, errors.New("replica: the database is replicated already: call replica.Start once")
	}
	name, onClose, err := bind(ctx, db)
	if err != nil {
		return nil, err
	}
	file, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	running.Lock()
	for _, r := range running.dbs {
		if os.SameFile(file, r.file) {
			twice = true
		}
	}
	running.Unlock()
	if twice {
		return nil, fmt.Errorf("replica: %s is replicated already, through another sql.DB: call replica.Start once for each database file", name)
	}
	if !o.singleWriter {
		if err := probe(ctx, client, path); err != nil {
			return nil, err
		}
	}
	files, err := listRemote(ctx, client, path)
	if err != nil {
		return nil, err
	}
	end, err := readEnd(ctx, client, files)
	if err != nil {
		return nil, err
	}
	r := &replicator{opt: o, store: store, log: o.logger, client: client, path: path, name: name, file: file, db: db,
		files: files, end: end, sched: defaultSchedule(o.retention), done: make(chan struct{}), busy: make(chan struct{}, 1)}
	if o.schedule != nil {
		o.schedule(&r.sched)
	}
	r.status.Latest = Point{TXID: uint64(end.txid), Time: end.time}
	r.top, r.checked = end.txid, r.sched.now()
	began := time.Now()
	r.c, err = capture.Open(ctx, name, capture.Options{
		Interval:         o.syncInterval,
		CheckpointFrames: o.checkpointFrames,
		Limit:            o.stagingLimit,
		Uploaded:         end.txid,
		OnError:          r.report,
		Hold:             true,
		Start: func(st capture.State) (capture.Plan, error) {
			return r.plan(ctx, st, replace)
		},
	})
	if r.restored != nil {
		os.Remove(r.restored.tmp)
	}
	switch {
	case errors.Is(err, replhook.ErrWritten):
		return nil, fmt.Errorf("replica: %s was written before replica.Start: call replica.Start right after sqlite.Open (or sql.Open), before migrations and queue.New", name)
	case errors.Is(err, capture.ErrNotAt), errors.Is(err, capture.ErrNotEmpty):
		// The database is not where the replica ends, or was written to
		// while the replica was restored for it.
		return nil, r.diverged(errApart, capture.State{}, nil)
	case err != nil:
		return nil, err
	}
	fail := func(err error) (*replicator, error) {
		// Held (Options.Hold): the staging folder stays locked until
		// Unlock.
		r.c.Close()
		r.c.Unlock()
		return nil, err
	}
	if r.dropMark {
		// The mark was for this start, or for a database gone: what it
		// asked for is staged.
		if err := capture.DropMark(name); err != nil {
			return fail(err)
		}
	}
	if r.dropFill {
		if err := capture.DropFill(name); err != nil {
			return fail(err)
		}
	}
	// sqlite.Stats reports Status while the file is attached.
	if err := replhook.SetStats(name, r.stats); err != nil {
		return fail(err)
	}
	if r.restored != nil {
		r.log.Info("replica: restored the database", "db", name, "url", store.URL, "txid", ltx.TXID(r.restored.txid), "took", time.Since(began).Round(time.Millisecond))
	}
	if r.rolled {
		r.log.Info("replica: uploading the database restored to an earlier state as the replica's next state", "db", name, "url", store.URL, "txid", end.txid+1)
	}
	r.stop, r.cancel = context.WithCancel(context.Background())
	running.Lock()
	if running.dbs == nil {
		running.dbs = map[*sql.DB]*replicator{}
	}
	running.dbs[db] = r
	running.Unlock()
	r.unbind = onClose(r.close)
	go r.run(r.stop)
	return r, nil
}

// bind is the database file of db, and onClose of replhook.Bind.
func bind(ctx context.Context, db *sql.DB) (name string, onClose func(func() error) func(), err error) {
	c, err := db.Conn(ctx)
	if err != nil {
		return "", nil, err
	}
	defer c.Close()
	err = c.Raw(func(dc any) error {
		name, onClose, err = replhook.Bind(dc)
		return err
	})
	return name, onClose, err
}

// find is the replicator of the database of db.
func find(ctx context.Context, db *sql.DB) (*replicator, error) {
	running.Lock()
	r := running.dbs[db]
	running.Unlock()
	if r != nil {
		return r, nil
	}
	// Another sql.DB of the file.
	name, _, err := bind(ctx, db)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(name); err == nil {
		running.Lock()
		defer running.Unlock()
		for _, r := range running.dbs {
			if os.SameFile(fi, r.file) {
				return r, nil
			}
		}
	}
	return nil, fmt.Errorf("replica: %s is not replicated: call replica.Start after opening the database", name)
}

// Sync stages what db committed up to now and uploads it. Once it returns,
// p holds every commit made before the call. Use it before answering a
// request whose write must not be lost with the machine.
func Sync(ctx context.Context, db *sql.DB) (p Point, err error) {
	r, err := find(ctx, db)
	if err != nil {
		return Point{}, err
	}
	if err := r.Sync(ctx); err != nil {
		return Point{}, err
	}
	return r.Status().Latest, nil
}

// Status is where replication of the database of db is now.
func Status(db *sql.DB) (State, error) {
	r, err := find(context.Background(), db)
	if err != nil {
		return State{}, err
	}
	return r.Status(), nil
}

// stats is Status for sqlite.Stats.
func (r *replicator) stats() replhook.Stats {
	s := r.Status()
	out := replhook.Stats{LatestTXID: s.Latest.TXID, LatestTime: s.Latest.Time, Lag: s.Lag, Pending: s.Pending}
	if s.Err != nil {
		out.Err = s.Err.Error()
	}
	return out
}

// report logs an error of the work in the background.
func (r *replicator) report(err error) {
	if r.opt.onError != nil {
		r.opt.onError(fromCapture(err))
	}
	attrs := []any{"db", r.name, "url", r.store.URL}
	switch {
	case errors.Is(err, capture.ErrFullCopy):
		r.log.Info("replica: uploading a full copy of the database", append(attrs, "why", err)...)
	case errors.Is(err, capture.ErrStagingFull):
		r.log.Error("replica: staging stopped at StagingLimit until what is staged is uploaded", append(attrs, "err", fromCapture(err))...)
	case errors.Is(err, ErrConflict):
		r.log.Error("replica: another process replicates to the replica: uploads stopped", append(attrs, "err", err)...)
	default:
		r.log.Error("replica: replication failed, and is tried again", append(attrs, "err", err)...)
	}
}

// fromCapture is err with ErrStagingFull under it when the capturer
// stopped staging at the limit.
func fromCapture(err error) error {
	if errors.Is(err, capture.ErrStagingFull) && !errors.Is(err, ErrStagingFull) {
		return fmt.Errorf("%w: %w", ErrStagingFull, err)
	}
	return err
}

func (r *replicator) uploaded() ltx.TXID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ltx.TXID(r.status.Latest.TXID)
}

func (r *replicator) conflict() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if errors.Is(r.status.Err, ErrConflict) {
		return r.status.Err
	}
	return nil
}

func (r *replicator) setStatus(f func(*State)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.status)
}

// Status is where replication is now.
func (r *replicator) Status() State {
	r.mu.Lock()
	s := r.status
	r.mu.Unlock()
	s.Pending = r.c.Pending()
	s.Lag = r.c.Lag(time.Now())
	if stopped := r.c.Stopped(); stopped != nil && !errors.Is(s.Err, ErrConflict) {
		s.Err = fromCapture(stopped)
	}
	return s
}

// Sync stages what was committed up to now and uploads it. When staging
// stopped at StagingLimit, it uploads what is staged first, so that staging
// goes on. Close ends it.
func (r *replicator) Sync(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.stop, cancel)()
	return fromCapture(r.sync(ctx))
}

// sync is Sync, also once Close started.
func (r *replicator) sync(ctx context.Context) error {
	err := r.c.Sync(ctx)
	if errors.Is(err, capture.ErrStagingFull) {
		if err := r.upload(ctx); err != nil {
			return err
		}
		err = r.c.Sync(ctx)
	}
	if err != nil {
		return err
	}
	return r.upload(ctx)
}

// close is what db.Close runs: it ends the Syncs under way, stages what is
// left, checkpoints, and uploads what is staged, within closeTime. What it
// could not upload stays staged, for the next Start. When staging stopped
// at StagingLimit, it first uploads what was staged, so that staging goes
// on with a full copy. If that fails, what was committed since is not
// staged, the error is under ErrStagingFull, and the next Start stages a
// full copy. It runs once.
func (r *replicator) close() error {
	r.closeOnce.Do(func() { r.closeErr = r.closeNow() })
	return r.closeErr
}

func (r *replicator) closeNow() error {
	running.Lock()
	if running.dbs[r.db] == r {
		delete(running.dbs, r.db)
	}
	running.Unlock()
	r.unbind()
	r.cancel()
	<-r.done
	ctx, cancel := context.WithTimeout(context.Background(), closeTime)
	defer cancel()
	// As a Sync: staging stopped at StagingLimit goes on only once what is
	// staged is uploaded, and the capturer stages nothing as it closes
	// then. The errors that matter come again below: the one of the
	// capturer, when staging is still stopped, and the one of the upload.
	r.sync(ctx)
	err := fromCapture(r.c.CloseBy(ctx))
	// The Syncs let go of busy soon, their requests ended. Another process
	// may stage the database once this one uploads no more.
	r.busy <- struct{}{}
	defer func() { <-r.busy }()
	if r.closed {
		return err
	}
	r.closed = true
	defer r.c.Unlock()
	if uerr := r.uploadHeld(ctx); uerr != nil {
		err = errors.Join(err, fmt.Errorf("replica: %d bytes staged and not uploaded stay in %s for the next replica.Start: %w", r.c.Pending(), r.c.Dir(), uerr))
	}
	return err
}

// errClosed is the error of an upload after Close.
var errClosed = errors.New("replica: closed")

// client is the client of the store and the path of the replica in the
// bucket.
func (s Store) client() (*s3.Client, string, error) {
	if s.URL == "" {
		return nil, "", errors.New("replica: Store.URL is empty: leave out replica.Start to run without replication")
	}
	scfg, path, err := parseURL(s.URL)
	if err != nil {
		return nil, "", err
	}
	scfg.Credentials, scfg.AllowHTTP = s.Credentials, s.AllowHTTP
	if scfg.Credentials == nil {
		scfg.Credentials = s3.EnvCredentials{}
	}
	if u, err := url.Parse(scfg.Endpoint); err == nil && u.Scheme == "http" {
		if host := u.Hostname(); host == "localhost" || net.ParseIP(host).IsLoopback() {
			scfg.AllowHTTP = true
		} else if !scfg.AllowHTTP {
			return nil, "", fmt.Errorf("replica: the endpoint %s is plain http: set Store.AllowHTTP to take it, as for a MinIO on another host", u.Redacted())
		}
	}
	client, err := s3.New(scfg)
	return client, path, err
}

// restored is the database Start restores into the database it opened.
type restored struct {
	tmp  string // the restored database, beside the database
	txid ltx.TXID
}

// plan decides how capture goes on, from what it found before it attaches
// the database: the staged files and whether the database holds nothing.
// It uploads the staged files a database that holds nothing leaves, and
// restores the replica to copy into it.
func (r *replicator) plan(ctx context.Context, st capture.State, replace bool) (capture.Plan, error) {
	if err := dropLeftovers(r.name); err != nil {
		return capture.Plan{}, err
	}
	mark, marked, err := capture.ReadMark(r.name)
	if err != nil {
		return capture.Plan{}, err
	}
	var m *capture.Mark
	if marked && !st.Empty {
		m = &mark
	}
	filled, isFilled, err := capture.ReadFill(r.name)
	if err != nil {
		return capture.Plan{}, err
	}
	var f *capture.FillMark
	if isFilled && !st.Empty {
		f = &filled
	}
	d, err := decide(r.end, st, m, f, replace)
	if errors.Is(err, errReplaceEmpty) {
		return capture.Plan{}, fmt.Errorf("replica: Replace refuses to put %s, which has no table, in the place of %s, a database of %d pages at TXID %s: "+
			"its states would be gone once Retention passes. To take the replica's state, move %[1]s, %[1]s-wal and %[1]s-replica away and call replica.Start",
			r.name, r.store.URL, r.end.pages, r.end.txid)
	}
	if err != nil {
		return capture.Plan{}, r.diverged(err, st, m)
	}
	r.dropMark = marked && (st.Empty || d == next)
	r.dropFill = isFilled || d == fill // a fill writes one
	end := capture.Restart{TXID: r.end.txid, Post: r.end.post}
	switch d {
	case resume:
		return capture.Plan{}, nil
	case first:
		return capture.Plan{Restart: &capture.Restart{}}, nil
	case next:
		r.rolled = m != nil
		return capture.Plan{Restart: &end}, nil
	case at:
		return capture.Plan{At: &end}, nil
	case atOrNext:
		return capture.Plan{At: &end, AtCopy: true}, nil
	case filledAt:
		// A copy into this database did not get to its end.
		return capture.Plan{At: &end, AtCopy: true, Page1: f.Page1}, nil
	case fill:
		return r.fill(ctx, st)
	}
	panic("replica: no plan")
}

// fill uploads the staged files that go on from the replica's end, if any,
// and restores the replica beside the database, to copy into it.
func (r *replicator) fill(ctx context.Context, st capture.State) (capture.Plan, error) {
	var plan capture.Plan
	for _, f := range st.Staged {
		if f.TXID <= r.end.txid {
			continue
		}
		// The database was moved away or deleted, and what was staged of
		// it is not in the replica yet: it goes first.
		if err := r.putFile(ctx, 0, r.stagedName(f)); err != nil {
			return capture.Plan{}, err
		}
		r.end = remoteEnd{txid: f.TXID, post: f.Post}
		plan.Uploaded = f.TXID
		r.setStatus(func(s *State) { s.Latest = Point{TXID: uint64(f.TXID), Time: f.Time} })
	}
	if r.end.txid == 0 {
		return plan, nil
	}
	p, err := restoreBeside(ctx, r.client, r.path, r.name, restoreOptions{})
	if err != nil {
		return capture.Plan{}, err
	}
	os.Remove(p.last)
	r.restored = &restored{tmp: p.tmp, txid: p.txid}
	page1, err := readPage1(p.tmp, p.pageSize)
	if err != nil {
		return capture.Plan{}, err
	}
	if r.opt.restoredHook != nil {
		r.opt.restoredHook()
	}
	if p.txid != r.end.txid {
		// The replica moved on since it was read: another process writes
		// to it.
		return capture.Plan{}, fmt.Errorf("%w: %s ended at TXID %s as Start began, and at TXID %s as it restored", ErrConflict, r.store.URL, r.end.txid, p.txid)
	}
	if err := rollbackMode(p.tmp); err != nil {
		return capture.Plan{}, err
	}
	end := capture.Restart{TXID: r.end.txid, Post: r.end.post}
	plan.Fill = p.tmp
	if p.pageSize != st.PageSize {
		if err := setPageSize(p.tmp, st.PageSize); err != nil {
			return capture.Plan{}, err
		}
		r.log.Warn("replica: the replica has another page size than the new database: it was restored with the page size of the database, and is uploaded whole",
			"db", r.name, "url", r.store.URL, "replica_page_size", p.pageSize, "page_size", st.PageSize,
			"keep", fmt.Sprintf("open the database with _pragma=page_size(%d) to keep %d", p.pageSize, p.pageSize))
		plan.Restart = &end
		return plan, nil
	}
	plan.At, plan.AtCopy, plan.Page1 = &end, true, page1
	return plan, nil
}

// readPage1 is page 1 of the database file name, of pages of size bytes.
func readPage1(name string, size int) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	page := make([]byte, size)
	if _, err := f.ReadAt(page, 0); err != nil {
		return nil, err
	}
	return page, nil
}

// stagedName is the file of the staged file f.
func (r *replicator) stagedName(f capture.StagedFile) string {
	return capture.StageDir(r.name) + string(os.PathSeparator) + ltx.FormatFilename(f.Min, f.TXID)
}

// What start does, by decide.
type decision int

const (
	resume   decision = iota // go on from the staged files
	first                    // drop the staged files, of another replica, and start the replica
	next                     // upload the database as the replica's next state
	at                       // go on from the replica's end, where the database is, else ErrDiverged
	atOrNext                 // go on from the replica's end, where the database is, else next
	fill                     // upload what is staged, restore the replica and copy it into the database
	filledAt                 // go on from the replica's end, which a copy whose start did not end put in the database
)

// errApart is the error of decide when the database and the replica went
// apart, which diverged tells in full.
var errApart = errors.New("apart")

// decide is what start does, from where the replica ends, what is staged,
// whether the database holds nothing, the mark of a restore to an earlier
// state and the mark of a copy into the database (nil for none).
func decide(end remoteEnd, st capture.State, mark *capture.Mark, filled *capture.FillMark, replace bool) (decision, error) {
	if replace && !st.Empty && !st.Tables && end.pages > 1 {
		// Most likely a database made again by mistake, which would take
		// the replica's place.
		return 0, errReplaceEmpty
	}
	var pending []capture.StagedFile
	for _, f := range st.Staged {
		if f.TXID > end.txid {
			pending = append(pending, f)
		}
	}
	// The staged files go on from the replica's end: from TXID 1 for an
	// empty one.
	on := end.txid == 0 && len(st.Staged) > 0 && st.Staged[0].TXID == 1
	for _, f := range st.Staged {
		if end.txid > 0 && (f.TXID == end.txid && f.Post == end.post || f.Min == end.txid+1 && f.Pre == end.post) {
			on = true
		}
	}
	switch {
	// A database that holds nothing is Start's also for Replace: its own
	// state would only empty the replica.
	case st.Empty && len(pending) > 0 && !on:
		return 0, errApart
	case st.Empty && (end.txid > 0 || len(pending) > 0):
		return fill, nil
	case st.Empty:
		return resume, nil
	case mark != nil && (replace || mark.End == end.txid && mark.Post == end.post):
		return next, nil
	case mark != nil:
		return 0, errApart
	case filled != nil && filled.TXID == end.txid && filled.Post == end.post:
		return filledAt, nil
	case end.txid == 0 && len(st.Staged) > 0 && !on:
		// Staged for another replica: nothing can go apart.
		return first, nil
	case end.txid == 0, on:
		return resume, nil
	case len(pending) == 0 && replace:
		return atOrNext, nil
	case len(pending) == 0:
		return at, nil
	case replace:
		return next, nil
	}
	return 0, errApart
}

// errReplaceEmpty is the error of decide for Replace of a replica that
// holds a database with a database that has no table.
var errReplaceEmpty = errors.New("replace with no table")

// diverged is the error of a start that found the database and the replica
// apart.
func (r *replicator) diverged(err error, st capture.State, mark *capture.Mark) error {
	if !errors.Is(err, errApart) && !errors.Is(err, capture.ErrNotAt) && !errors.Is(err, capture.ErrNotEmpty) {
		return err
	}
	ways := fmt.Sprintf("If the replica holds the data you want (a new machine, a database made again by a migration or a test): stop the program, "+
		"move %[1]s, %[1]s-wal and %[1]s-replica away, and start it again with replica.Start called before anything writes to the database, "+
		"migrations too, also those another process runs: Start restores the replica. "+
		"Only if %[1]s is the data to keep and what the replica holds after it is to go: call replica.Replace once in place of replica.Start. "+
		"It uploads %[1]s as the replica's newest state, and the replica's states before it can be restored for Retention more, not after.", r.name)
	switch {
	case mark != nil:
		return fmt.Errorf("%w: %s was restored to TXID %s when %s ended at TXID %s, and the replica moved on since: it ends at TXID %s. %s",
			ErrDiverged, r.name, mark.Restored, r.store.URL, mark.End, r.end.txid, ways)
	case st.Empty:
		return fmt.Errorf("%w: %s holds nothing, and its staging folder %s-replica holds changes that %s does not lead to (it ends at TXID %s). %s",
			ErrDiverged, r.name, r.name, r.store.URL, r.end.txid, ways)
	}
	return fmt.Errorf("%w: %s ends at TXID %s, and %s holds data it does not lead to. %s", ErrDiverged, r.store.URL, r.end.txid, r.name, ways)
}

// dropLeftovers removes what a restore into the database name killed on
// the way left beside it (restoreBeside): name.<16 hex digits>.restoring
// and the .ltx beside it. Nothing else writes those names: Restore and
// RestoreFile refuse a name that is there, and Start holds the staging
// folder of name.
func dropLeftovers(name string) error {
	dir, base := filepath.Split(name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), base+".")
		if !ok {
			continue
		}
		id, tail, _ := strings.Cut(rest, ".")
		if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" || tail != "restoring" && tail != "restoring.ltx" {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
