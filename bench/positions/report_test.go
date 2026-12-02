// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"math"
	"strings"
	"testing"
)

func TestMedian(t *testing.T) {
	if Median([]float64{3, 1, 2}) != 2 || Median([]float64{4, 1, 2, 3}) != 2.5 || !math.IsNaN(Median(nil)) {
		t.Error("median")
	}
}

func TestSpreadSaysWhereTheFormalLayoutSits(t *testing.T) {
	ps := Protocol()
	var rs []Record
	add := func(side, pos string, round, rep, attempt int, scan, point float64, disturbed bool) {
		rs = append(rs, Record{Side: side, Pos: pos, Kind: "run", Round: round, Rep: rep, Attempt: attempt,
			Metrics: map[string]float64{"Scan": scan, "Point": point}, Disturbed: disturbed})
	}
	for round := range 2 {
		for i, p := range ps[1:5] {
			add("main", p.String(), round, 0, 0, 100+float64(i), 10, false)
			add("other", p.String(), round, 0, 0, 1, 1, false)
		}
		for rep := range 3 {
			add("main", ps[0].String(), round, rep, 0, 101.5, 9, false)
		}
	}
	// A block run again: its last attempt counts.
	add("main", ps[4].String(), 1, 0, 1, 103, 10, true)
	add("main", ps[4].String(), 1, 0, 0, 900, 10, false)
	// A failed process does not.
	rs = append(rs, Record{Side: "main", Pos: ps[1].String(), Kind: "run", Round: 1, Attempt: 2, Err: "boom", Metrics: map[string]float64{"Scan": 1}})
	rows, err := Spread(rs, "run", "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Metric != "Point" || rows[1].Metric != "Scan" {
		t.Fatalf("rows %+v", rows)
	}
	s := rows[1]
	if s.Min != 100 || s.Max != 103 || s.MinPos != ps[1].String() || s.MaxPos != ps[4].String() || s.Median != 101.5 || s.Formal != 101.5 || s.Rank != 3 || s.Disturbed != 1 {
		t.Errorf("Scan %+v", s)
	}
	if math.Abs(s.Range()-0.03) > 1e-12 {
		t.Errorf("range %v", s.Range())
	}
	if p := rows[0]; p.Formal != 9 || p.Rank != 1 || p.Range() != 0 {
		t.Errorf("Point %+v", p)
	}
	var b strings.Builder
	WriteSpread(&b, rows, true)
	for _, want := range []string{"| Scan | 4 | 100 | 103 | 3.00% | 101.5 | 101.5 | +0.00% | 3 of 5 |", "| Point | 4 | 10 | 10 | 0.00% | 10 | 9 | -10.00% | 1 of 5 |", "| 0.0.0.0.0 | 9 (-10.00%) | 101.5 (+0.00%) |", "Scan: 1 processes still ran disturbed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
	if _, err := Spread(rs, "run", "nosuch"); err == nil {
		t.Error("a side without records has a spread")
	}
}
