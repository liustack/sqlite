// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queuewatch gives package watcher what it needs of package queue
// and queue does not offer its users. Package queue fills it in as it is
// initialized.
package queuewatch

import (
	"context"
	"database/sql"
	"time"
)

// Prefix starts the names of the queues of package watcher. queue.New
// refuses such a name, unless given Option.
const Prefix = "watcher:"

// Table is the table of messages of the queues of package watcher: the
// default one of queue.New. Its triggers write to it.
const Table = "_liustack_queue"

// Config is how a queue of package watcher differs from the others. Its
// cleanup keeps a message that waits however long it waits, and keeps
// every dead message until it expires.
type Config struct {
	// Expired runs in the transaction that drops n dead messages that
	// expired, before it commits, to count them: its error rolls the
	// transaction back.
	Expired func(ctx context.Context, tx *sql.Tx, n int64) error
	// DeadFor is how long a dead message is kept from when it died, 30
	// days when 0. Tests make it short.
	DeadFor time.Duration
}

// Option gives the queue.Option that makes a queue one of package watcher,
// with c.
var Option func(c Config) any
