// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package cdc_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/cdc"
	"github.com/liustack/sqlite/queue"
)

// The example of docs/realtime.md: the blocks below are the Go blocks of the
// doc, as they are. TestRealtimeDocExample checks that, and the tests run
// the code.

// A client is one connected browser.
type client struct {
	ch   chan []byte
	keep func(*cdc.Change) bool
}

// A hub sends each change to the clients that want it.
type hub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
}

func newHub() *hub { return &hub{clients: map[*client]struct{}{}} }

func (h *hub) register(keep func(*cdc.Change) bool) *client {
	c := &client{ch: make(chan []byte, 16), keep: keep}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *hub) unregister(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

// broadcast never waits for a client. One whose buffer is full is dropped
// and its channel closed, and its stream ends: the browser connects again.
func (h *hub) broadcast(change *cdc.Change, msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if !c.keep(change) {
			continue
		}
		select {
		case c.ch <- msg:
		default:
			delete(h.clients, c)
			close(c.ch)
		}
	}
}

// publish is the handler of Consume. A Missed message says changes may be
// lost: the browsers load the rows again as they connect again.
func (h *hub) publish(ctx context.Context, m *queue.Message) error {
	c, err := cdc.Decode(m)
	if errors.Is(err, cdc.ErrChangesLost) {
		log.Println(err)
		return nil
	}
	if err != nil {
		return err
	}
	msg, err := json.Marshal(map[string]any{"op": c.Op.String(), "new": c.New, "old": c.Old})
	if err != nil {
		return err
	}
	h.broadcast(c, msg)
	return nil
}

// events is the stream of one browser.
func (h *hub) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	// Decide per user here: look at the session, and let a change through
	// only when the user may see the row.
	c := h.register(func(*cdc.Change) bool { return true })
	defer h.unregister(c)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	for {
		select {
		case msg, ok := <-c.ch:
			if !ok {
				return // dropped for being too slow
			}
			fmt.Fprintf(w, "data: %s\n\n", msg)
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// serve watches the orders table and gives the handler of the app.
func serve(ctx context.Context, db *sql.DB) (http.Handler, error) {
	q, err := cdc.Watch(ctx, db, "orders", cdc.Columns("status", "total"))
	if err != nil {
		return nil, err
	}
	sub, err := q.Subscribe(ctx, "push")
	if err != nil {
		return nil, err
	}
	h := newHub()
	go func() {
		err := sub.Consume(ctx, h.publish, queue.OnError(func(err error) { log.Println("watch orders:", err) }))
		if ctx.Err() == nil {
			log.Println("watch orders ended:", err)
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", h.events)
	// The routes of the app go here, such as GET /orders, which gives the
	// current rows.
	return mux, nil
}

func TestRealtimeSSE(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE orders (id INTEGER PRIMARY KEY, status TEXT NOT NULL, total REAL NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler, err := serve(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// The browser: connected once the response head is there.
	res, err := http.Get(srv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q", ct)
	}
	lines := make(chan string)
	go func() {
		s := bufio.NewScanner(res.Body)
		for s.Scan() {
			if strings.HasPrefix(s.Text(), "data: ") {
				lines <- strings.TrimPrefix(s.Text(), "data: ")
			}
		}
		close(lines)
	}()

	// Another goroutine writes, as a handler of the app would.
	go func() {
		if _, err := db.Exec(`INSERT INTO orders (status, total) VALUES ('paid', 12.5)`); err != nil {
			t.Error(err)
		}
	}()

	select {
	case line := <-lines:
		var ev struct {
			Op  string
			New map[string]any
			Old map[string]any
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if ev.Op != "INSERT" || ev.Old != nil || ev.New["id"] != float64(1) || ev.New["status"] != "paid" || ev.New["total"] != 12.5 {
			t.Fatalf("event %s", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event within 10s")
	}
}

func TestRealtimeHub(t *testing.T) {
	h := newHub()
	all := func(*cdc.Change) bool { return true }
	none := func(*cdc.Change) bool { return false }
	slow, skipped := h.register(all), h.register(none)
	for i := range 17 {
		h.broadcast(&cdc.Change{}, []byte{byte(i)})
	}
	// The slow client got its 16 messages, then was dropped.
	n := 0
	for range slow.ch {
		n++
	}
	if n != 16 {
		t.Fatalf("slow client got %d messages, want 16", n)
	}
	if len(skipped.ch) != 0 {
		t.Fatal("a client that does not want the change got it")
	}
	h.unregister(slow) // after a drop: nothing to do
	h.unregister(skipped)
	if len(h.clients) != 0 {
		t.Fatalf("%d clients left", len(h.clients))
	}
}

// goBlocks gives the lines of each Go block of the Markdown file path,
// without the leading spaces and tabs, and without the blank lines.
func goBlocks(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var blocks [][]string
	var block []string
	in := false
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		switch {
		case !in && line == "```go":
			in, block = true, nil
		case in && line == "```":
			in = false
			blocks = append(blocks, block)
		case in && line != "":
			block = append(block, line)
		}
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return blocks
}

// code is line without its comment, or "" for a line that is a comment.
func code(line string) string {
	if strings.HasPrefix(line, "//") {
		return ""
	}
	if i := strings.Index(line, " //"); i >= 0 {
		return line[:i]
	}
	return line
}

// Each Go block of docs/realtime.md is in this file as it is, with its
// comments. The blocks of the Chinese doc are the same code, with their
// comments translated.
func TestRealtimeDocExample(t *testing.T) {
	blocks := goBlocks(t, filepath.Join("..", "docs", "realtime.md"))
	if len(blocks) == 0 {
		t.Fatal("docs/realtime.md has no Go block")
	}
	src, err := os.ReadFile("doc_example_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(src), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	for _, b := range blocks {
		found := false
		for i := range lines {
			if i+len(b) <= len(lines) && slices.Equal(lines[i:i+len(b)], b) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("this block of docs/realtime.md is not in doc_example_test.go as it is:\n%s", strings.Join(b, "\n"))
		}
	}
	zh := goBlocks(t, filepath.Join("..", "docs", "realtime.zh-CN.md"))
	if len(zh) != len(blocks) {
		t.Fatalf("docs/realtime.zh-CN.md has %d Go blocks, docs/realtime.md %d", len(zh), len(blocks))
	}
	for i := range blocks {
		var en, cn []string
		for _, l := range blocks[i] {
			if c := code(l); c != "" {
				en = append(en, c)
			}
		}
		for _, l := range zh[i] {
			if c := code(l); c != "" {
				cn = append(cn, c)
			}
		}
		if !slices.Equal(en, cn) {
			t.Errorf("Go block %d of docs/realtime.zh-CN.md is not the code of docs/realtime.md:\n%s", i+1, strings.Join(cn, "\n"))
		}
	}
}
