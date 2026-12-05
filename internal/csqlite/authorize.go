// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"fmt"
	"math"
)

// Authorizer is the program's rules for the statements of a connection,
// as sqlite3_set_authorizer takes them: op is SQLite's action code, and a,
// b, db and trigger its four strings, "" for none. It returns SQLITE_OK (0),
// SQLITE_DENY (1) or SQLITE_IGNORE (2). An error, or a panic, denies the
// statement, and becomes the error of the prepare that asked.
type Authorizer func(op int, a, b, db, trigger string) (int, error)

// askOffset is goClassifyWord.ask (engine/os.c), from the start of the
// word: askOn while goClassify asks the authorizer of the connection, with
// askOwn while the host prepares or runs a statement of its own.
const (
	askOffset = 20
	askOn     = 1 // GO_ASK
	askOwn    = 2 // GO_OWN
)

// SetAuthorizer makes f the authorizer of the connection, asked by
// goClassify after it sorted each statement: about every statement of
// Prepare, and every statement SQLite prepares for one, as it prepares it
// or as it runs. About those of PrepareOwn and Exec it is not asked, only
// about what SQLite does beneath them (PrepareOwn). Like
// sqlite3_set_authorizer, it expires every statement of the connection
// (expire), so that each is prepared again, and asked about, before it
// next runs: also those SQLite's own virtual tables keep, which the host
// does not see.
func (c *Conn) SetAuthorizer(f Authorizer) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	c.st.auth = f
	// An error of the authorizer before is not one of a call to come
	// (errOf): a step clears it only while the connection has one
	// (stepBegin).
	c.st.authErr = nil
	for s := c.stmts; s != nil; s = s.next {
		s.asks = f != nil
	}
	var v int32
	if f != nil {
		v = askOn
	}
	*(*int32)(at(c.classifyWord() + askOffset)) = v
	return c.expire()
}

// expire expires every statement of the connection, as
// sqlite3_set_authorizer does (sqlite3ExpirePreparedStatements): SQLite
// prepares each again in its next sqlite3_step, under the authorizer and
// the limits the connection has then. The statements R*Tree and FTS5
// prepared and keep are among them. sqlite3_limit expires nothing, and
// SQLite has no other call that expires them all, so this installs
// goClassify again, with the same word.
func (c *Conn) expire() error {
	return c.err(int(int32(go_classify(c.sp, c.db, c.classifyWord()))))
}

// setOwn marks, or no longer marks, what SQLite prepares from now on as
// the host's own statement (goOwnAction). Only on a connection with an
// authorizer.
func (c *Conn) setOwn(on bool) {
	v := int32(askOn)
	if on {
		v |= askOwn
	}
	*(*int32)(at(c.classifyWord() + askOffset)) = v
}

// SQLite's answers of an authorizer (sqlite3.h).
const (
	authOK     = 0
	authDeny   = 1
	authIgnore = 2
)

// host_authorize asks the authorizer of the connection of sp. A panic of
// the driver's here marks the connection broken and denies the statement.
func host_authorize(sp, op, a, b, db, trigger uintptr) (ret uintptr) {
	defer failWith(sp, &ret, authDeny)
	v, ok := stacks.Load(stackBase(sp))
	if !ok {
		panic("csqlite: an authorizer ran on a stack the host did not make")
	}
	s := v.(*stack)
	r, err := authorize(s.auth, int(int32(op)), cstring(a), cstring(b), cstring(db), cstring(trigger))
	if err == nil && r != authOK && r != authDeny && r != authIgnore {
		err = fmt.Errorf("the authorizer returned %d", r)
	}
	if err != nil {
		// The first of the call, for the error of the call (errOf).
		if s.authErr == nil {
			s.authErr = err
		}
		return authDeny
	}
	return uintptr(r)
}

// authorize runs the program's authorizer and turns a panic in it into an
// error.
func authorize(f Authorizer, op int, a, b, db, trigger string) (r int, err error) {
	defer func() {
		if e := recover(); e != nil {
			r, err = authDeny, fmt.Errorf("panic in the authorizer: %v", e)
		}
	}()
	return f(op, a, b, db, trigger)
}

// SetLimit sets the run-time limit id of the connection to n
// (sqlite3_limit): SQLite lowers n to the most it was built with. It
// expires every statement of the connection (expire), so that each is
// prepared again under the limit before it next runs: sqlite3_limit
// itself leaves them as they are, and the limits on what a statement may
// be (its length, its program, its columns) are checked as it is
// prepared.
func (c *Conn) SetLimit(id, n int) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if n < 0 || n > math.MaxInt32 {
		// sqlite3_limit takes a C int, and reads a negative one as a
		// question.
		return fmt.Errorf("csqlite: limit %d: %d is not from 0 to %d", id, n, math.MaxInt32)
	}
	sqlite3_limit(c.sp, c.db, uintptr(id), uintptr(n))
	return c.expire()
}

// dbConfigDefensive is SQLITE_DBCONFIG_DEFENSIVE (sqlite3.h).
const dbConfigDefensive = 1010

// SetDefensive turns SQLITE_DBCONFIG_DEFENSIVE on for the connection.
func (c *Conn) SetDefensive() error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	return c.err(int(int32(go_db_config(c.sp, c.db, dbConfigDefensive, 1))))
}

// Own says the statement is the host's own (PrepareOwn).
func (s *Stmt) Own() bool { return s.own }
