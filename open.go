// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"
)

// poolSize is the most connections a pool set up by SetPool has, and the
// most it keeps idle. Each connection that reads keeps a page cache of up
// to 2 MiB, so a pool holds about 180 MB at most. Writes that come at the
// same time commit together only when each has a connection, so the limit
// is also the most writes of one commit.
const poolSize = 64

// poolIdleTime is how long a connection of a file stays idle before the
// pool closes it, and gives its page cache back. A variable for the tests.
var poolIdleTime = 5 * time.Minute

// Open opens the database dsn names, as sql.Open("sqlite", dsn) does, sets
// up its pool as SetPool does, and connects once: a name that cannot be
// opened fails here and not at the first query.
//
//	db, err := sqlite.Open("app.db")
//
// Open does not use the registered name of the driver, so it also works in
// a program that imports another driver named "sqlite". opts are the
// options NewConnector takes.
func Open(dsn string, opts ...Option) (*sql.DB, error) {
	c, err := NewConnector(dsn, opts...)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	if err := SetPool(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// SetPool sets up the pool of db, a database of this driver that something
// else opened, as Open does:
//
//   - At most 64 connections, all of them kept when idle. database/sql
//     keeps 2 and has no limit: with more goroutines than that it closes
//     and opens connections all the time, and a burst of requests opens a
//     connection each, with a page cache each.
//   - A connection idle for 5 minutes is closed, so the memory of a burst
//     comes back.
//   - A database that lives in one connection (":memory:", a temporary
//     database) gets a pool of one connection that is never closed, so
//     that every call sees the same database.
//
// It connects once to see which database db is. What the program sets on db
// afterwards holds.
func SetPool(db *sql.DB) error {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	var file, shared bool
	err = c.Raw(func(dc any) error {
		cn, ok := dc.(*conn)
		if !ok {
			return errors.New("sqlite: SetPool: not a database of this driver")
		}
		file, shared = cn.wl != nil, cn.sharedMemory
		return nil
	})
	if cerr := c.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	size, idle := poolSize, poolIdleTime
	if !file {
		// A database in memory is gone with its last connection.
		idle = 0
		if !shared {
			size = 1
		}
	}
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	db.SetConnMaxIdleTime(idle)
	return nil
}

// sharedMemory says the connector opens a memory database that its
// connections share: one of SQLite's memdb VFS whose name starts with a
// slash (https://sqlite.org/c3ref/open.html, "vfs=memdb"). Every other
// database without a file lives in one connection.
func (c *Connector) sharedMemory() bool {
	name, query, _ := strings.Cut(c.name, "?")
	q, err := url.ParseQuery(query)
	return err == nil && q.Get("vfs") == "memdb" && strings.HasPrefix(name, "file:/")
}
