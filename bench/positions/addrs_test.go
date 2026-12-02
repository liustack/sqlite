// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBodyStartSkipsTheFrameSetUpAndTheNOPs(t *testing.T) {
	// The start of sqlite3VdbeExec in a linux/amd64 binary: the stack check,
	// PUSHQ BP, MOVQ SP, BP, SUBQ $0x180, SP, then the NOPs of PCALIGN $16.
	prologue := []byte{0x64, 0x4c, 0x8b, 0x34, 0x25, 0xf8, 0xff, 0xff, 0xff, 0x4c, 0x8d, 0xa4, 0x24, 0xf8, 0xfe, 0xff, 0xff,
		0x4d, 0x3b, 0x66, 0x10, 0x0f, 0x86, 0x56, 0xe0, 0x01, 0x00, 0x55, 0x48, 0x89, 0xe5, 0x48, 0x81, 0xec, 0x80, 0x01, 0, 0}
	body := []byte{0x4c, 0x8b, 0xa4, 0x24, 0x90, 0x01, 0, 0}
	code := append(append(append([]byte{}, prologue...), nop9...), nops[1]...)
	if got, want := mustBody(t, append(append([]byte{}, code...), body...)), uint64(len(prologue)+10); got != want {
		t.Errorf("body at %d, want %d", got, want)
	}
	// a front of 16: two NOPs of 8 bytes more
	code = append(append(code, nops[8]...), nops[8]...)
	if got, want := mustBody(t, append(code, body...)), uint64(len(prologue)+26); got != want {
		t.Errorf("body with a front of 16 at %d, want %d", got, want)
	}
	// a small frame: SUBQ $imm8, SP
	small := []byte{0x55, 0x48, 0x89, 0xe5, 0x48, 0x83, 0xec, 0x10, 0x90, 0x4c}
	if got := mustBody(t, small); got != 9 {
		t.Errorf("body of a small frame at %d, want 9", got)
	}
	if _, err := bodyStart([]byte{0x55, 0x90, 0x90, 0x4c, 0, 0, 0, 0, 0}); err == nil {
		t.Error("a function without SUBQ of SP has a body")
	}
}

func mustBody(t *testing.T, code []byte) uint64 {
	t.Helper()
	b, err := bodyStart(code)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// formalLayout is a small binary: two functions of the runtime, the engine
// (its first function, libc, the function before sqlite3_step, the virtual
// machine, the btree, its last function) and two Go functions after it.
func formalLayout() Layout {
	syms := []Sym{
		{"runtime.mallocgc", 0x1000, false},
		{"runtime.memmove", 0x1100, false},
		{"goasm_chunked_memmove", 0x2000, true},
		{"memcmp", 0x2100, true},
		{"sqlite3_exec", 0x2200, true},
		{StepFunc, 0x2400, true},
		{"sqlite3_column_type", 0x2500, true},
		{VMFunc, 0x2600, true},
		{"sqlite3BtreeNext", 0x9000, true},
		{"getCellInfo", 0x9100, true},
		{"parserAddExprIdListTerm", 0x9200, true},
		{"database/sql.(*Rows).Next", 0x9400, false},
		{"github.com/liustack/sqlite.(*rows).ScanColumn", 0x9500, false},
	}
	return Layout{Syms: syms, VM: 0x2600, VMBody: 0x2630, Rodata: 0x200000}
}

// moved is the formal layout at p, as a binary built right would have it.
func moved(p Position) Layout {
	f := formalLayout()
	sec, err := FindSections(f)
	if err != nil {
		panic(err)
	}
	m := p.Moves()
	l := Layout{Rodata: f.Rodata + 4096*uint64((m[3]+4095)/4096)}
	for _, s := range f.Syms {
		if k := sec.Section(s.Addr, f.VM); k >= 0 {
			s.Addr += uint64(m[k])
		}
		l.Syms = append(l.Syms, s)
	}
	l.VM = f.VM + uint64(m[1])
	l.VMBody = f.VMBody + uint64(m[1]+p.Front)
	return l
}

func TestFindSections(t *testing.T) {
	sec, err := FindSections(formalLayout())
	if err != nil {
		t.Fatal(err)
	}
	if sec.Pads != (Pads{"goasm_chunked_memmove", "sqlite3_exec", VMFunc, "parserAddExprIdListTerm"}) {
		t.Errorf("pads %v", sec.Pads)
	}
	f := formalLayout()
	for _, c := range []struct {
		addr uint64
		want int
	}{{0x1100, -1}, {0x2000, -1}, {0x2100, 0}, {0x2200, 0}, {0x2400, 1}, {0x2600, 1}, {0x9000, 2}, {0x9200, 2}, {0x9400, 3}} {
		if got := sec.Section(c.addr, f.VM); got != c.want {
			t.Errorf("%#x is in section %d, want %d", c.addr, got, c.want)
		}
	}
	// sqlite3_step right after a Go function: no shift can go there
	f.Syms[4].Engine = false
	if _, err := FindSections(f); err == nil || !strings.Contains(err.Error(), "not one of the engine") {
		t.Errorf("err %v", err)
	}
}

func TestCheckLayoutTakesARightLanding(t *testing.T) {
	for _, p := range Protocol() {
		if err := CheckLayout(formalLayout(), moved(p), p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestCheckLayoutFindsAWrongLanding(t *testing.T) {
	p := Protocol()[5]
	for _, c := range []struct {
		name string
		edit func(*Layout)
		want string
	}{
		{"the runtime moved", func(l *Layout) { l.Syms[1].Addr += 32 }, "runtime.memmove, before the engine, moved by 32"},
		{"the first engine function moved", func(l *Layout) { l.Syms[2].Addr += 32 }, "goasm_chunked_memmove, before the engine"},
		{"a function of the engine section", func(l *Layout) { l.Syms[3].Addr += 32 }, "memcmp, in section engine"},
		{"the virtual machine", func(l *Layout) { l.Syms[6].Addr -= 32 }, "sqlite3_column_type, in section vm"},
		{"the btree", func(l *Layout) { l.Syms[9].Addr += 16 }, "getCellInfo, in section btree"},
		{"the Go code after the engine", func(l *Layout) { l.Syms[12].Addr += 64 }, "ScanColumn, in section go"},
		{"a missing function", func(l *Layout) { l.Syms = l.Syms[:len(l.Syms)-1] }, "no function github.com/liustack/sqlite.(*rows).ScanColumn"},
		{"the body", func(l *Layout) { l.VMBody -= 16 }, "the body of sqlite3VdbeExec"},
		{"the data", func(l *Layout) { l.Rodata += 64 }, "not by whole pages"},
	} {
		l := moved(p)
		c.edit(&l)
		if err := CheckLayout(formalLayout(), l, p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
	}
	// a binary at another layout than its name says
	if err := CheckLayout(formalLayout(), moved(Protocol()[6]), p); err == nil {
		t.Error("a binary of layout 6 passes as layout 5")
	}
	// a section with nothing in it
	f := formalLayout()
	f.Syms = append(f.Syms[:11:11], f.Syms[11+2:]...)
	if err := CheckLayout(f, f, Formal); err == nil || !strings.Contains(err.Error(), "no function in section go") {
		t.Errorf("err %v", err)
	}
}

func TestWriteLayoutReplacesTheRowOfABinary(t *testing.T) {
	dir := t.TempDir()
	l := formalLayout()
	for _, h := range []string{"aaa", "bbb"} {
		if err := WriteLayout(dir, "main@0.0.0.0.0", LayoutRow("main@0.0.0.0.0", h, l, Formal.Moves())); err != nil {
			t.Fatal(err)
		}
	}
	p := Protocol()[1]
	if err := WriteLayout(dir, BinName("main", p), LayoutRow(BinName("main", p), "ccc", moved(p), p.Moves())); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "layouts.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || lines[0] != LayoutHeader() || !strings.HasPrefix(lines[1], "main@0.0.0.0.0\tbbb\t0x2630\t") ||
		!strings.HasSuffix(lines[2], "\t1312\t1824\t2880\t3424") {
		t.Errorf("layouts.tsv:\n%s", b)
	}
	if err := os.WriteFile(filepath.Join(dir, "layouts.tsv"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteLayout(dir, "x", "x"); err == nil {
		t.Error("a file of other columns is overwritten")
	}
}
