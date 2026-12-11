// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package minioleft

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// deadPid is the pid of a process that has ended.
func deadPid(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// proc is a process the test started, reaped by one goroutine.
type proc struct {
	pid  int
	done chan struct{}
}

// sleeper starts a process that sleeps and has dir in its arguments, as
// minio has its data directory.
func sleeper(t *testing.T, dir string) *proc {
	t.Helper()
	c := exec.Command("sh", "-c", "sleep 20 & wait", "sh", dir)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{pid: c.Process.Pid, done: make(chan struct{})}
	go func() { c.Wait(); close(p.done) }()
	t.Cleanup(func() { c.Process.Kill(); <-p.done })
	return p
}

func alive(p *proc) bool {
	select {
	case <-p.done:
		return false
	case <-time.After(2 * time.Second):
		return true
	}
}

func mkdir(t *testing.T, parent, name string) string {
	t.Helper()
	d := filepath.Join(parent, dirPrefix+name)
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCleanStale(t *testing.T) {
	parent := t.TempDir()

	// A dead owner and a minio that still runs: both go.
	dead := mkdir(t, parent, "dead")
	m := sleeper(t, dead)
	writePids(dead, deadPid(t), m.pid)

	// A dead owner and a pid that now belongs to another program: the
	// process stays, the directory goes.
	recycled := mkdir(t, parent, "recycled")
	other := sleeper(t, "/somewhere/else")
	writePids(recycled, deadPid(t), other.pid)

	// A live owner: left alone, with its minio.
	live := mkdir(t, parent, "live")
	lm := sleeper(t, live)
	writePids(live, os.Getpid(), lm.pid)

	// No pid file yet (being made), and a directory that is not ours.
	fresh := mkdir(t, parent, "fresh")
	foreign := filepath.Join(parent, "keep")
	if err := os.Mkdir(foreign, 0o755); err != nil {
		t.Fatal(err)
	}

	cleanStale(parent)

	for _, d := range []string{dead, recycled} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s was not removed (%v)", d, err)
		}
	}
	for _, d := range []string{live, fresh, foreign} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed: %v", d, err)
		}
	}
	if alive(m) {
		t.Error("the minio of the dead owner still runs")
	}
	if !alive(other) {
		t.Error("a process that is not minio was killed")
	}
	if !alive(lm) {
		t.Error("the minio of a live owner was killed")
	}
}
