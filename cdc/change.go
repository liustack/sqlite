// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package cdc

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/liustack/sqlite/internal/queuecdc"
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

// Change is a change of a row of a watched table, as Decode gives it.
//
// New and Old are JSON objects with a member for each column the change
// carries: the primary key, and the columns given with Columns. A value is
// as SQLite has it, with two exceptions JSON has no way to say: a BLOB is
// {"$blob":"<hex>"}, and an infinite REAL is {"$real":"inf"} or
// {"$real":"-inf"}. Values decodes them, and so do the types Blob and Real
// as fields of a struct. An integer is written in full, but past 2^53
// decoding it into a float64 (an any, say) loses digits: decode it into an
// int64, or with Values. A NaN is NULL in SQLite, and null here.
//
// The message of the change has the rest: its ID, the same each time it is
// handed out and for each subscription, and PublishedAt, when the row was
// written, to the millisecond.
type Change struct {
	Op Op
	// New is the row after an INSERT or an UPDATE, nil for a DELETE: as
	// it was right after the statement wrote it, which a later statement
	// of the same transaction, or a trigger, may have changed since.
	New json.RawMessage
	// Old is the row before an UPDATE or a DELETE, nil for an INSERT.
	Old json.RawMessage
}

// body is a change as its trigger writes it.
type body struct {
	Op  string          `json:"op"`
	New json.RawMessage `json:"new"`
	Old json.RawMessage `json:"old"`
}

// missedOp is the op of a Missed message, which says that the triggers of
// the table were found gone, and made again: written in their place in the
// queue, before the changes of the triggers made again.
const missedOp = "MISSED"

// missedBody is the body of a Missed message.
const missedBody = `{"op":"` + missedOp + `"}`

// Decode reads a message of the queue Watch gave: the change of a row, or,
// for a message that says changes may be lost, an error under
// ErrChangesLost. That message comes where the triggers of the table were
// found gone and made again, as after a migration that dropped the table
// and made it again: the writes made in between have no change.
func Decode(m *queue.Message) (*Change, error) {
	low, ok := strings.CutPrefix(m.Queue, queuecdc.Prefix)
	if !ok {
		return nil, fmt.Errorf("cdc: message %d of queue %q is not a change: Decode reads the messages of the queue Watch gives", m.ID, m.Queue)
	}
	var d body
	if err := json.Unmarshal(m.Body, &d); err != nil {
		return nil, fmt.Errorf("cdc: change %d: %w", m.ID, err)
	}
	if d.Op == missedOp {
		return nil, fmt.Errorf("%w: table %q lost its triggers while it was watched, as when a migration drops the table and makes it again, and they were found gone at %s: they are made again, and the writes made without them have no change",
			ErrChangesLost, low, m.PublishedAt.Format(time.RFC3339))
	}
	op, ok := ops[d.Op]
	if !ok {
		return nil, fmt.Errorf("cdc: change %d: no op %q", m.ID, d.Op)
	}
	return &Change{Op: op, New: d.New, Old: d.Old}, nil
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
		return nil, fmt.Errorf("cdc: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		x, err := value(v)
		if err != nil {
			return nil, fmt.Errorf("cdc: column %s: %w", k, err)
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
		return fmt.Errorf("cdc: a Blob wants {\"$blob\":\"<hex>\"}, not %s", data)
	}
	x, err := hex.DecodeString(*v.Hex)
	if err != nil {
		return fmt.Errorf("cdc: $blob: %w", err)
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
			return fmt.Errorf("cdc: a Real wants a number or {\"$real\":\"inf\"}, not %s", data)
		}
		f, err := infinity(*v.S)
		if err != nil {
			return fmt.Errorf("cdc: %w", err)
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
