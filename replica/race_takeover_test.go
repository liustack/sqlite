// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/replhook"
)

// Start of a process that follows returns while its waiter may take over
// at once: under the race detector, nothing it returns races with that.
func TestStartReturnsBesideTakeover(t *testing.T) {
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(real+"-replica", 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(replhook.LockFile(real), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := replhook.LockExclusive(f); !ok || err != nil {
		t.Fatal(ok, err)
	}
	const url = "s3://bucket/app.db?endpoint=http://127.0.0.1:1"
	if err := writeStateFile(real, stateFile{PID: os.Getppid(), ID: "x", Phase: phaseReady, URL: url}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := start(ctx, db, Store{URL: url}, []Option{func(o *options) { o.manual = true }}); err != nil {
		t.Fatal(err)
	}
	f.Close() // the waiter takes the lock at its next look
	running.Lock()
	n := running.dbs[db]
	running.Unlock()
	select {
	case <-n.waited:
	case <-time.After(5 * time.Second):
		t.Fatal("no takeover")
	}
	if n.holder() == nil {
		t.Fatal("the waiter did not take over")
	}
}
