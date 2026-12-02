// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
)

// Median returns the middle value (the mean of the two middle ones for an even count).
func Median(x []float64) float64 {
	if len(x) == 0 {
		return math.NaN()
	}
	s := slices.Clone(x)
	slices.Sort(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// Final returns the record that counts for each process of the kind: the
// last attempt of a side at a position in a round and rep.
func Final(rs []Record, kind string) []Record {
	type k struct {
		side, pos  string
		round, rep int
	}
	idx := map[k]int{}
	var out []Record
	for _, r := range rs {
		if r.Kind != kind || r.Err != "" {
			continue
		}
		key := k{r.Side, r.Pos, r.Round, r.Rep}
		if i, ok := idx[key]; ok {
			if r.Attempt >= out[i].Attempt {
				out[i] = r
			}
			continue
		}
		idx[key] = len(out)
		out = append(out, r)
	}
	return out
}

// SpreadRow is how one metric of one side moves with the layout.
type SpreadRow struct {
	Metric string
	// PerPos is the median of the processes at each layout.
	PerPos map[string]float64
	// Min, Max and Median are over the layouts other than the formal one.
	Min, Max, Median float64
	MinPos, MaxPos   string
	// Formal is the median of the processes at the formal layout, and Rank
	// its place among all the layouts, 1 the fastest.
	Formal float64
	Rank   int
	// Disturbed counts the processes of the metric whose last attempt still
	// ran disturbed.
	Disturbed int
}

// Range is the spread of the layouts: Max / Min - 1.
func (r SpreadRow) Range() float64 { return r.Max/r.Min - 1 }

// Spread reads the records of one side and says, for every metric, how far
// its time moves over the layouts and where the formal layout sits.
func Spread(rs []Record, kind, side string) ([]SpreadRow, error) {
	vals := map[string]map[string][]float64{} // metric, pos
	disturbed := map[string]int{}
	for _, r := range Final(rs, kind) {
		if r.Side != side {
			continue
		}
		for m, x := range r.Metrics {
			if vals[m] == nil {
				vals[m] = map[string][]float64{}
			}
			vals[m][r.Pos] = append(vals[m][r.Pos], x)
			if r.Disturbed {
				disturbed[m]++
			}
		}
	}
	if len(vals) == 0 {
		return nil, fmt.Errorf("no records of side %q of kind %q", side, kind)
	}
	var rows []SpreadRow
	for _, m := range slices.Sorted(func(yield func(string) bool) {
		for k := range vals {
			if !yield(k) {
				return
			}
		}
	}) {
		row := SpreadRow{Metric: m, PerPos: map[string]float64{}, Min: math.Inf(1), Max: math.Inf(-1), Formal: math.NaN(), Disturbed: disturbed[m]}
		var others []float64
		for pos, x := range vals[m] {
			v := Median(x)
			row.PerPos[pos] = v
			if pos == Formal.String() {
				row.Formal = v
				continue
			}
			others = append(others, v)
			if v < row.Min || v == row.Min && pos < row.MinPos {
				row.Min, row.MinPos = v, pos
			}
			if v > row.Max || v == row.Max && pos < row.MaxPos {
				row.Max, row.MaxPos = v, pos
			}
		}
		if len(others) == 0 {
			return nil, fmt.Errorf("metric %s: no layout but the formal one", m)
		}
		row.Median = Median(others)
		if !math.IsNaN(row.Formal) {
			row.Rank = 1
			for _, v := range others {
				if v < row.Formal {
					row.Rank++
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// WriteSpread writes the rows of Spread as a Markdown table, and with detail
// the median of each metric at each layout.
func WriteSpread(w io.Writer, rows []SpreadRow, detail bool) {
	fmt.Fprintln(w, "| metric | layouts | fastest | slowest | range | median of the layouts | formal | formal against the median | formal rank |")
	fmt.Fprintln(w, "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, r := range rows {
		vs := "-"
		rank := "-"
		if !math.IsNaN(r.Formal) {
			vs = fmt.Sprintf("%+.2f%%", 100*(r.Formal/r.Median-1))
			rank = fmt.Sprintf("%d of %d", r.Rank, len(r.PerPos))
		}
		fmt.Fprintf(w, "| %s | %d | %.4g | %.4g | %.2f%% | %.4g | %.4g | %s | %s |\n", r.Metric, len(r.PerPos)-btoi(!math.IsNaN(r.Formal)),
			r.Min, r.Max, 100*r.Range(), r.Median, r.Formal, vs, rank)
	}
	for _, r := range rows {
		if r.Disturbed > 0 {
			fmt.Fprintf(w, "\n%s: %d processes still ran disturbed after all their tries.\n", r.Metric, r.Disturbed)
		}
	}
	if !detail || len(rows) == 0 {
		return
	}
	ps := slices.Collect(func(yield func(string) bool) {
		for p := range rows[0].PerPos {
			if !yield(p) {
				return
			}
		}
	})
	sort.Strings(ps)
	fmt.Fprintf(w, "\n| layout | %s |\n| --- |%s\n", strings.Join(metricNames(rows), " | "), strings.Repeat(" ---: |", len(rows)))
	for _, p := range ps {
		cells := make([]string, len(rows))
		for i, r := range rows {
			if v, ok := r.PerPos[p]; ok {
				cells[i] = fmt.Sprintf("%.4g (%+.2f%%)", v, 100*(v/r.Median-1))
			}
		}
		fmt.Fprintf(w, "| %s | %s |\n", p, strings.Join(cells, " | "))
	}
}

func metricNames(rows []SpreadRow) []string {
	var n []string
	for _, r := range rows {
		n = append(n, r.Metric)
	}
	return n
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
