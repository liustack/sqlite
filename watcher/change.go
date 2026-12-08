// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/liustack/sqlite/queue"
)

// Op is what a write did to a row.
type Op uint8

// The writes a table is watched for.
const (
	Insert Op = 1 + iota
	Update
	Delete
)

// ops are the Ops by their names in the body of a change.
var ops = map[string]Op{"INSERT": Insert, "UPDATE": Update, "DELETE": Delete}

// String gives the SQL keyword of the Op: INSERT, UPDATE or DELETE.
func (o Op) String() string {
	switch o {
	case Insert:
		return "INSERT"
	case Update:
		return "UPDATE"
	case Delete:
		return "DELETE"
	}
	return fmt.Sprintf("Op(%d)", uint8(o))
}

// Change is a change of a row of a watched table, as a handler gets it.
//
// New and Old are JSON objects with a member for each column the change
// carries: the primary key, and the columns given with Columns. A value is
// as SQLite has it, with two exceptions JSON has no way to say: a BLOB is
// {"$blob":"<hex>"}, and an infinite REAL is {"$real":"inf"} or
// {"$real":"-inf"}. Values decodes them, and so do the types Blob and Real
// as fields of a struct. An integer is written in full, but past 2^53
// decoding it into a float64 (an any, say) loses digits: decode it into an
// int64, or with Values. A NaN is NULL in SQLite, and null here.
type Change struct {
	// ID is the same each time the change is handed to a handler, and no
	// other change of the table has it: a key to handle it once.
	ID int64
	Op Op
	// New is the row after an INSERT or an UPDATE, nil for a DELETE: as
	// it was right after the statement wrote it, which a later statement
	// of the same transaction, or a trigger, may have changed since.
	New json.RawMessage
	// Old is the row before an UPDATE or a DELETE, nil for an INSERT.
	Old json.RawMessage
	// At is when the row was written, to the millisecond.
	At time.Time
	// Attempt is how many times the change was handed out, this time with
	// them: 1 the first time. For a change listed by Dead, how many times
	// it was handed out before it died.
	Attempt int
	// Error is the error of the attempt before, "" the first time. For a
	// change listed by Dead, why it died.
	Error string
}

// body is a change as its trigger writes it.
type body struct {
	Op  string          `json:"op"`
	New json.RawMessage `json:"new"`
	Old json.RawMessage `json:"old"`
}

// changeOf decodes the body of a change.
func changeOf(id int64, b []byte, at time.Time, attempt int, why string) (*Change, error) {
	var d body
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("watcher: change %d: %w", id, err)
	}
	op, ok := ops[d.Op]
	if !ok {
		return nil, fmt.Errorf("watcher: change %d: no op %q", id, d.Op)
	}
	return &Change{ID: id, Op: op, New: d.New, Old: d.Old, At: at, Attempt: attempt, Error: why}, nil
}

// changeOfMessage decodes a message of the queue of a table.
func changeOfMessage(m *queue.Message) (*Change, error) {
	return changeOf(m.ID, m.Body, m.PublishedAt, m.Attempt, m.Error)
}

// Values decodes a row of a change, New or Old, into a map from the name of
// each column to its value: nil for NULL, int64 for an INTEGER, float64 for
// a REAL (infinite ones too), string for TEXT and []byte for a BLOB. A nil
// row gives a nil map.
func Values(row json.RawMessage) (map[string]any, error) {
	if len(row) == 0 {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(row))
	d.UseNumber()
	var raw map[string]any
	if err := d.Decode(&raw); err != nil {
		return nil, fmt.Errorf("watcher: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		x, err := value(v)
		if err != nil {
			return nil, fmt.Errorf("watcher: column %s: %w", k, err)
		}
		out[k] = x
	}
	return out, nil
}

// value is a value of a row, as encoding/json decoded it with UseNumber,
// as Values gives it.
func value(v any) (any, error) {
	switch v := v.(type) {
	case nil, string:
		return v, nil
	case json.Number:
		if i, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return i, nil
		}
		return strconv.ParseFloat(string(v), 64)
	case map[string]any:
		if len(v) == 1 {
			if h, ok := v["$blob"].(string); ok {
				return hex.DecodeString(h)
			}
			if r, ok := v["$real"].(string); ok {
				return infinity(r)
			}
		}
	}
	return nil, fmt.Errorf("not a value of a change: %v", v)
}

// infinity is the float64 of the $real of an infinite REAL.
func infinity(s string) (float64, error) {
	switch s {
	case "inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	}
	return 0, fmt.Errorf("$real %q: want inf or -inf", s)
}

// Blob is a BLOB column of a change, as a field of a struct that New or Old
// decodes into: it decodes {"$blob":"<hex>"}, and null as nil. A []byte
// field would want base64.
type Blob []byte

// UnmarshalJSON decodes {"$blob":"<hex>"}, and null as nil.
func (b *Blob) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*b = nil
		return nil
	}
	var v struct {
		Hex *string `json:"$blob"`
	}
	if err := json.Unmarshal(data, &v); err != nil || v.Hex == nil {
		return fmt.Errorf("watcher: a Blob wants {\"$blob\":\"<hex>\"}, not %s", data)
	}
	x, err := hex.DecodeString(*v.Hex)
	if err != nil {
		return fmt.Errorf("watcher: $blob: %w", err)
	}
	*b = x
	return nil
}

// Real is a REAL column of a change, as a field of a struct that New or Old
// decodes into: it decodes a number, and {"$real":"inf"} and
// {"$real":"-inf"}, which a float64 field would refuse. null leaves it as
// it is, as with a float64.
type Real float64

// UnmarshalJSON decodes a number, {"$real":"inf"} or {"$real":"-inf"}.
func (r *Real) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	if len(data) > 0 && data[0] == '{' {
		var v struct {
			S *string `json:"$real"`
		}
		if err := json.Unmarshal(data, &v); err != nil || v.S == nil {
			return fmt.Errorf("watcher: a Real wants a number or {\"$real\":\"inf\"}, not %s", data)
		}
		f, err := infinity(*v.S)
		if err != nil {
			return fmt.Errorf("watcher: %w", err)
		}
		*r = Real(f)
		return nil
	}
	var f float64
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	*r = Real(f)
	return nil
}
