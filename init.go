// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
)

// WithInit makes fn run once on each new connection of the connector, as
// the connection opens: after the driver set it up (the PRAGMAs of the DSN,
// WAL mode) and before the rules of WithAuthorizer, WithLimit and
// WithDefensive hold. What fn runs is the program's own, and the authorizer
// is not asked about it: an ATTACH of another file that the rules then
// deny, a PRAGMA they deny, a temporary table.
//
//	sqlite.WithInit(func(ctx context.Context, c driver.ExecerContext) error {
//		_, err := c.ExecContext(ctx, "ATTACH ? AS aux",
//			[]driver.NamedValue{{Ordinal: 1, Value: "aux.db"}})
//		return err
//	})
//
// c runs statements as a connection of database/sql does, the arguments
// numbered from 1. Use it only in fn, on the goroutine that runs fn: not
// after fn returns, and not from a goroutine fn starts. An error of fn
// fails the open of the connection with that error, as does a transaction
// fn leaves open. fn is not a transaction: what it wrote and committed
// before the error stays in the database, and only a transaction it left
// open is rolled back. A connector has one init: a second one, from
// WithInit or Register, fails the connector.
//
// A connection whose init changed it, with an ATTACH or a PRAGMA that sets
// something, no longer has its writes merged with those of other
// connections, as for any connection that changed itself
// (docs/group-commit.md). An init that only writes keeps them merged.
func WithInit(fn func(ctx context.Context, c driver.ExecerContext) error) Option {
	return Option{func(o *options) error {
		switch {
		case fn == nil:
			return errors.New("sqlite: the init is nil")
		case o.init != nil:
			return errors.New("sqlite: a connector has one init, and was given two")
		}
		o.init = fn
		return nil
	}}
}

// initConn is the connection as the init of WithInit gets it: Exec only,
// so that the program keeps no statement of it. What SQLite keeps of
// what it ran (the statements of FTS5 and R*Tree) is expired as the rules
// are set (setUpRules), and prepared again under them before it next
// runs.
type initConn struct {
	c *conn
	// done says the init returned: the rules hold from then, and what c
	// runs would be asked about.
	done bool
}

var errInitDone = errors.New("sqlite: the connection of WithInit is used after its init returned")

func (ic *initConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ic.done {
		return nil, errInitDone
	}
	// database/sql converts the arguments before they reach the driver
	// (CheckNamedValue): here they come straight from the program.
	conv := make([]driver.NamedValue, len(args))
	for i, a := range args {
		v, err := convert(a.Value)
		if err != nil {
			return nil, fmt.Errorf("sqlite: argument %d: %w", a.Ordinal, err)
		}
		a.Value = v
		conv[i] = a
	}
	return ic.c.ExecContext(ctx, query, conv)
}

// start runs the init of the connector on conn, which setUp set up, and
// then gives conn the rules. A failure, or a panic of the init, closes
// conn.
func (c *Connector) start(ctx context.Context, conn *conn) (err error) {
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	if fn := c.opts.init; fn != nil {
		// No batch of other callers runs on conn until its rules hold,
		// and its own writes run on it: they are not asked about, and
		// would be on a connection of the batch. While alone, conn keeps
		// no write (keepsWrite).
		alone := conn.alone
		conn.alone = true
		ic := &initConn{c: conn}
		err = func() error {
			// Also when fn panics: the connection is closed then, and the
			// program may have kept ic.
			defer func() { ic.done = true }()
			return fn(ctx, ic)
		}()
		conn.alone = alone
		if err != nil {
			return fmt.Errorf("sqlite: init: %w", err)
		}
		if !conn.c.AutoCommit() {
			return errors.New("sqlite: init: it left a transaction open")
		}
	}
	if err := c.opts.setUpRules(conn.c); err != nil {
		return err
	}
	ok = true
	return nil
}
