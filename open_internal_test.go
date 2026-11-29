// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"
)

// otherConnector opens connections that are not this driver's.
type otherConnector struct{}

type otherConn struct{}

func (otherConnector) Connect(context.Context) (driver.Conn, error) { return otherConn{}, nil }
func (otherConnector) Driver() driver.Driver                        { return nil }
func (otherConn) Prepare(string) (driver.Stmt, error)               { return nil, driver.ErrSkip }
func (otherConn) Close() error                                      { return nil }
func (otherConn) Begin() (driver.Tx, error)                         { return nil, driver.ErrSkip }

func TestOptimizePoolOfAnotherDriver(t *testing.T) {
	db := sql.OpenDB(otherConnector{})
	defer db.Close()
	if err := OptimizePool(db); err == nil {
		t.Fatal("OptimizePool of another driver's database gave no error")
	}
}

// An idle connection of a file is closed after poolIdleTime. One of a
// database in memory never is: the database would be gone with it.
func TestPoolIdleTime(t *testing.T) {
	old := poolIdleTime
	poolIdleTime = 20 * time.Millisecond
	defer func() { poolIdleTime = old }()

	db, err := Open(mPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mExec(t, db, `CREATE TABLE t (x)`)
	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().MaxIdleTimeClosed == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no idle connection of a file was closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mExec(t, db, `INSERT INTO t VALUES (1)`)

	var mems []*sql.DB
	for _, dsn := range []string{":memory:", "file:/idle-memdb?vfs=memdb"} {
		mem, err := Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer mem.Close()
		mExec(t, mem, `CREATE TABLE t (x)`)
		mems = append(mems, mem)
	}
	// database/sql looks for idle connections to close once a second at
	// the most, each pool at its own time.
	time.Sleep(1500 * time.Millisecond)
	for _, mem := range mems {
		if n := mem.Stats().MaxIdleTimeClosed; n != 0 {
			t.Errorf("%d idle connections of a database in memory closed", n)
		}
		mExec(t, mem, `INSERT INTO t VALUES (1)`)
	}
}
