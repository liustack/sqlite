// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/liustack/sqlite/queue"
)

// errRead is what fn returns in followBatch to end Follow after a batch.
var errRead = errors.New("read a batch")

// followBatch runs Follow of q from pos until it hands over a batch, and
// gives the bodies and the position after it, or the error Follow
// returned. With no message within a second it gives none, and pos.
func followBatch(t *testing.T, q *queue.Queue, pos queue.Pos) ([]string, queue.Pos, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var bodies []string
	err := q.Follow(ctx, pos, func(ms []*queue.Message, p queue.Pos) error {
		for _, m := range ms {
			bodies = append(bodies, string(m.Body))
		}
		pos = p
		return errRead
	})
	switch {
	case errors.Is(err, errRead):
		return bodies, pos, nil
	case ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded):
		return nil, pos, nil
	}
	return nil, pos, err
}

// mustFollow is followBatch that fails the test on an error.
func mustFollow(t *testing.T, q *queue.Queue, pos queue.Pos) ([]string, queue.Pos) {
	t.Helper()
	bodies, p, err := followBatch(t, q, pos)
	if err != nil {
		t.Fatalf("Follow: %v", err)
	}
	return bodies, p
}

// openQueue opens the database name and gives its queue kept, which the
// database has.
func openQueue(t *testing.T, name string) *queue.Queue {
	t.Helper()
	db := openDB(t, name)
	q, err := queue.New(t.Context(), db, "kept")
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// A database restored from its replica at a state before a position was
// read (the replica behind the database that was lost) gives ErrGap from
// that position: once the restored state has not reached it, and once it
// gave the same IDs to other messages. A position the restored state still
// holds reads on, and so does every position once the replica has all of
// the database.
func TestFollowAfterRestore(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	r := newReplica(t, name, cfg)
	q, err := queue.New(t.Context(), r.db, "kept", queue.Retain(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pub := func(q *queue.Queue, body string) {
		t.Helper()
		if err := q.Publish(t.Context(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	pub(q, "a")
	pos0, err := q.Last(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub(q, "b")
	got, posB := mustFollow(t, q, pos0)
	if !slices.Equal(got, []string{"b"}) {
		t.Fatalf("Follow from Last gave %v, want b", got)
	}
	syncNow(t, r)
	upToB := r.Status().Uploaded
	pub(q, "c")
	got, posC := mustFollow(t, q, posB)
	if !slices.Equal(got, []string{"c"}) {
		t.Fatalf("Follow from b gave %v, want c", got)
	}
	syncNow(t, r)
	upToC := r.Status().Uploaded
	if upToC <= upToB {
		t.Fatalf("TXID %d after %d", upToC, upToB)
	}

	// The replica as it was before c: the database lost c.
	behind, _ := restoreTo(t, cfg, restoreAt{TXID: upToB})
	rq := openQueue(t, behind)
	if _, _, err := followBatch(t, rq, posC); !errors.Is(err, queue.ErrGap) {
		t.Fatalf("Follow from c in the state before c: %v, want ErrGap", err)
	}
	// The restored database gives the ID of c to another message.
	pub(rq, "other c")
	if _, _, err := followBatch(t, rq, posC); !errors.Is(err, queue.ErrGap) {
		t.Fatalf("Follow from c once its ID went to another message: %v, want ErrGap", err)
	}
	// The positions the restored state holds read on.
	for name, p := range map[string]queue.Pos{"a": pos0, "b": posB} {
		got, _ := mustFollow(t, rq, p)
		want := []string{"other c"}
		if name != "b" {
			want = []string{"b", "other c"}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Follow from %s in the restored database gave %v, want %v", name, got, want)
		}
	}

	// The replica with all of the database: c is there, and the position
	// after it reads on.
	whole, _ := restoreTo(t, cfg, restoreAt{})
	wq := openQueue(t, whole)
	pub(wq, "d")
	if got, _ := mustFollow(t, wq, posC); !slices.Equal(got, []string{"d"}) {
		t.Fatalf("Follow from c in the database restored whole gave %v, want d", got)
	}
}
