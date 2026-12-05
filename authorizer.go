// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"fmt"
	"math"

	"github.com/liustack/sqlite/internal/csqlite"
)

// Authorizer is the program's rules for the statements it runs, given with
// WithAuthorizer: SQLite's own authorizer callback
// (https://sqlite.org/c3ref/set_authorizer.html).
//
// SQLite calls it as it prepares a statement, once for each thing the
// statement does: each table and column it reads, each table it writes, each
// function it calls, and so on. action says what, and arg3, arg4, schema and
// trigger are SQLite's four strings, "" where SQLite gives none: the third
// and fourth arguments of the callback, whose meaning depends on the action
// (see each Action constant), the database ("main", "temp" or the name of an
// attached one), and the trigger or view the access comes from.
//
// It returns AuthAllow, AuthDeny (the prepare fails with an error of code
// AUTH, or ERROR for ActionFunction, as SQLite gives it) or AuthIgnore (for
// ActionRead the column reads as NULL, for the other actions SQLite skips
// them or denies them, as its docs say). An error, or a panic, denies the
// statement, which fails with an error of code AUTH that unwraps to that
// error: the connection stays good.
//
// SQLite may prepare a statement again before it runs it, when the schema
// changed, and asks again then. The driver may also prepare a statement
// twice (one that reads PRAGMA wal_autocheckpoint), which asks twice. It
// also asks about the statements it prepares for one, as it prepares it or
// as it runs: R*Tree and FTS5 read and write their tables so, and a table
// such as pragma_table_info runs its PRAGMA.
//
// The only statements it is not asked about are those of WithInit, which
// run before it is set, and the driver's own. Of the driver's own, only
// what the statement itself does is left out: BEGIN, COMMIT and ROLLBACK,
// the SAVEPOINTs of group commit, the PRAGMAs of the DSN and those the
// driver reads, and the SQL of package queue on its tables. Everything
// SQLite does beneath them is asked about, as for the program's own: the
// triggers they fire, the views they read, and what SQLite prepares as they
// run. So a COMMIT or a write of group commit fails when the rules deny
// what FTS5 writes to its tables as it commits, and a trigger of the
// program on a table of the queue is held to the rules.
//
// It may run on any connection of the connector, from several goroutines at
// once. It must not use the database, and must give the same answer for the
// same arguments for the life of the connector: group commit runs a write on
// another connection of the connector, which asks it again, and kept
// statements are not asked again unless SQLite prepares them again.
type Authorizer func(action AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error)

// AuthResult is the answer of an Authorizer.
type AuthResult int

// The answers of an Authorizer: SQLITE_OK, SQLITE_DENY and SQLITE_IGNORE.
const (
	AuthAllow  AuthResult = 0
	AuthDeny   AuthResult = 1
	AuthIgnore AuthResult = 2
)

// AuthAction is what SQLite asks an Authorizer about: its action codes
// (https://sqlite.org/c3ref/c_alter_table.html). The comment of each says
// what arg3 and arg4 hold. TestAuthorizerConstantsMatchHeader checks them
// against sqlite3.h.
type AuthAction int

const (
	ActionCreateIndex       AuthAction = 1  // CREATE INDEX: index name, table name
	ActionCreateTable       AuthAction = 2  // CREATE TABLE: table name, ""
	ActionCreateTempIndex   AuthAction = 3  // CREATE TEMP INDEX: index name, table name
	ActionCreateTempTable   AuthAction = 4  // CREATE TEMP TABLE: table name, ""
	ActionCreateTempTrigger AuthAction = 5  // CREATE TEMP TRIGGER: trigger name, table name
	ActionCreateTempView    AuthAction = 6  // CREATE TEMP VIEW: view name, ""
	ActionCreateTrigger     AuthAction = 7  // CREATE TRIGGER: trigger name, table name
	ActionCreateView        AuthAction = 8  // CREATE VIEW: view name, ""
	ActionDelete            AuthAction = 9  // DELETE: table name, ""
	ActionDropIndex         AuthAction = 10 // DROP INDEX: index name, table name
	ActionDropTable         AuthAction = 11 // DROP TABLE: table name, ""
	ActionDropTempIndex     AuthAction = 12 // DROP INDEX of a temp index: index name, table name
	ActionDropTempTable     AuthAction = 13 // DROP TABLE of a temp table: table name, ""
	ActionDropTempTrigger   AuthAction = 14 // DROP TRIGGER of a temp trigger: trigger name, table name
	ActionDropTempView      AuthAction = 15 // DROP VIEW of a temp view: view name, ""
	ActionDropTrigger       AuthAction = 16 // DROP TRIGGER: trigger name, table name
	ActionDropView          AuthAction = 17 // DROP VIEW: view name, ""
	ActionInsert            AuthAction = 18 // INSERT into a table: table name, ""
	ActionPragma            AuthAction = 19 // PRAGMA: its name, its argument or ""
	ActionRead              AuthAction = 20 // a column read: table name, column name ("" for a table none of whose columns is read)
	ActionSelect            AuthAction = 21 // a SELECT, also one inside another statement: "", ""
	ActionTransaction       AuthAction = 22 // BEGIN, COMMIT, END or ROLLBACK: the operation, ""
	ActionUpdate            AuthAction = 23 // a column UPDATE sets: table name, column name
	ActionAttach            AuthAction = 24 // ATTACH: the file name when it is a string literal, else ""
	ActionDetach            AuthAction = 25 // DETACH: the database name, ""
	ActionAlterTable        AuthAction = 26 // ALTER TABLE: the database name, table name
	ActionReindex           AuthAction = 27 // REINDEX: index name, ""
	ActionAnalyze           AuthAction = 28 // ANALYZE: table name, ""
	ActionCreateVtable      AuthAction = 29 // CREATE VIRTUAL TABLE: table name, module name
	ActionDropVtable        AuthAction = 30 // DROP TABLE of a virtual table: table name, module name
	ActionFunction          AuthAction = 31 // a function call: "", function name
	ActionSavepoint         AuthAction = 32 // SAVEPOINT, RELEASE or ROLLBACK TO: the operation, savepoint name
	ActionRecursive         AuthAction = 33 // a recursive common table expression: "", ""
)

// WithAuthorizer makes fn the authorizer of every connection of the
// connector (see Authorizer). A connector has one: a second one, from
// WithAuthorizer or Register, fails the connector.
//
// The driver promises nothing about security with it. It is SQLite's
// interface, and the rules are the program's own. SQLite's advice for SQL
// that is not trusted is at https://sqlite.org/security.html. Some things
// SQLite does not ask an authorizer about: the columns compared by USING or
// NATURAL JOIN, and the calls of functions in generated columns, which it
// asks about only as the CREATE TABLE that holds them runs: not as it
// reads the schema of a table that exists, not as a statement reads the
// column, not as ALTER TABLE ... ADD COLUMN adds one. PRAGMA
// trusted_schema=OFF refuses a function not marked Innocuous in the
// schema, by failing every statement that uses a table of the database.
// mode=ro does not stop ATTACH. FTS5 runs PRAGMA data_version as it
// evaluates MATCH, which asks about ActionPragma with arg3 "data_version"
// and arg4 "": rules that deny every PRAGMA make every MATCH fail.
func WithAuthorizer(fn Authorizer) Option {
	return Option{func(o *options) error {
		switch {
		case fn == nil:
			return errors.New("sqlite: the authorizer is nil")
		case o.auth != nil:
			return errors.New("sqlite: a connector has one authorizer, and was given two")
		}
		o.auth = func(op int, a, b, db, trigger string) (int, error) {
			r, err := fn(AuthAction(op), a, b, db, trigger)
			return int(r), err
		}
		return nil
	}}
}

// Limit is a run-time limit of SQLite, for WithLimit
// (https://sqlite.org/c3ref/c_limit_attached.html).
type Limit int

// The limits of sqlite3_limit, each SQLITE_LIMIT_ and the name in sqlite3.h.
const (
	LimitLength            Limit = 0  // the length of a string or BLOB, or of a row, in bytes
	LimitSQLLength         Limit = 1  // the length of the SQL of a statement, in bytes
	LimitColumn            Limit = 2  // the columns of a table, an index, a result, ORDER BY or GROUP BY
	LimitExprDepth         Limit = 3  // the depth of an expression, and of nested subqueries and views
	LimitCompoundSelect    Limit = 4  // the terms of a compound SELECT (UNION and the like)
	LimitVDBEOp            Limit = 5  // the instructions of the program of a statement
	LimitFunctionArg       Limit = 6  // the arguments of a function
	LimitAttached          Limit = 7  // the databases attached with ATTACH
	LimitLikePatternLength Limit = 8  // the length of the pattern of LIKE or GLOB
	LimitVariableNumber    Limit = 9  // the largest number of a parameter
	LimitTriggerDepth      Limit = 10 // the depth of triggers that fire triggers
	LimitWorkerThreads     Limit = 11 // the threads a statement may start (the driver's SQLite starts none)
	LimitParserDepth       Limit = 12 // the depth of the parser's stack
	LimitSchema            Limit = 13 // the tables, indexes, triggers and views of a schema
	LimitTriggerSteps      Limit = 14 // the statements of a trigger
)

// WithLimit sets limit to n on every connection of the connector, with
// sqlite3_limit (https://sqlite.org/limits.html), n from 0 to math.MaxInt32
// (a C int). SQLite lowers n to the most it was built with. A later
// WithLimit of the same limit wins. The limit holds for every statement of
// the connection, also the driver's own and those of package queue: a limit
// too low for them fails them.
func WithLimit(limit Limit, n int) Option {
	return Option{func(o *options) error {
		switch {
		case limit < LimitLength || limit > LimitTriggerSteps:
			return fmt.Errorf("sqlite: unknown limit %d", int(limit))
		case n < 0 || n > math.MaxInt32:
			return fmt.Errorf("sqlite: limit %d: %d, want 0 to %d", int(limit), n, math.MaxInt32)
		}
		o.limits = append(o.limits, [2]int{int(limit), n})
		return nil
	}}
}

// WithDefensive turns on SQLITE_DBCONFIG_DEFENSIVE on every connection of
// the connector (https://sqlite.org/c3ref/c_dbconfig_defensive.html): SQL
// cannot corrupt the database on purpose, as with PRAGMA writable_schema=ON,
// which then does nothing.
func WithDefensive() Option {
	return Option{func(o *options) error {
		o.defensive = true
		return nil
	}}
}

// setUpRules gives a new connection the authorizer, limits and defensive
// mode of the options, once it is set up and its init ran
// (Connector.start). SetLimit and SetAuthorizer expire the statements the
// connection has then, as sqlite3_set_authorizer does: those SQLite's
// virtual tables prepared and keep while the init used their tables are
// prepared again under the rules before they next run.
func (o *options) setUpRules(c *csqlite.Conn) error {
	for _, l := range o.limits {
		if err := c.SetLimit(l[0], l[1]); err != nil {
			return err
		}
	}
	if o.defensive {
		if err := c.SetDefensive(); err != nil {
			return fmt.Errorf("sqlite: defensive: %w", err)
		}
	}
	if o.auth != nil {
		if err := c.SetAuthorizer(o.auth); err != nil {
			return err
		}
	}
	return nil
}
