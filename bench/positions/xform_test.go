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

const twoFuncs = `#include "textflag.h"

TEXT ·f(SB), $16-8
	NO_LOCAL_POINTERS
#ifdef GOOS_windows
	LEAQ -12288(SP), R12
	CMPQ R12, 16(R14)
	JHI 2(PC)
	CALL ·goasm_room(SB)
	BYTE $0x90
#endif
	PCALIGN $16
	QUAD $0x0000019024a48b4c
	RET

TEXT ·g(SB), NOSPLIT, $0-0
	PCALIGN $16
	QUAD $0x0000019824ac8b4c
	RET
`

func writeAsm(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, s := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestShiftGoesAfterTheRET(t *testing.T) {
	dir := writeAsm(t, map[string]string{"a_amd64.s": twoFuncs, "b_amd64.s": "TEXT ·h(SB), $0-0\n\tPCALIGN $16\n\tRET\n"})
	if err := Transform(dir, []Op{{OpShift, "f", 3}}); err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Join(dir, "a_amd64.s"))
	want := strings.Replace(twoFuncs, "8b4c\n\tRET\n\nTEXT ·g", "8b4c\n\tRET\n\tBYTE $0x0f\n\tBYTE $0x1f\n\tBYTE $0x00\n\nTEXT ·g", 1)
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// the last function of a file, without a newline at the end
	dir = writeAsm(t, map[string]string{"a_amd64.s": strings.TrimSuffix(twoFuncs, "\n")})
	if err := Transform(dir, []Op{{OpShift, "g", 1}}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "a_amd64.s")); !strings.HasSuffix(got, "8b4c\n\tRET\n\tBYTE $0x90\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestShiftRefusesAFunctionThatDoesNotEndWithRET(t *testing.T) {
	dir := writeAsm(t, map[string]string{"a_amd64.s": "TEXT ·f(SB), $0-0\n\tPCALIGN $16\n\tRET\n\tQUAD $0x1\n"})
	if err := Transform(dir, []Op{{OpShift, "f", 32}}); err == nil || !strings.Contains(err.Error(), "does not end with its RET") {
		t.Errorf("err %v", err)
	}
}

func TestFrontGoesAfterThePCALIGN(t *testing.T) {
	dir := writeAsm(t, map[string]string{"a_amd64.s": twoFuncs})
	if err := Transform(dir, []Op{{OpFront, "f", 16}, {OpFront, "g", 32}}); err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Join(dir, "a_amd64.s"))
	sixteen := strings.Repeat("\tBYTE $0x0f\n\tBYTE $0x1f\n\tBYTE $0x84\n"+strings.Repeat("\tBYTE $0x00\n", 5), 2)
	want := strings.Replace(twoFuncs, "#endif\n\tPCALIGN $16\n", "#endif\n\tPCALIGN $16\n"+sixteen, 1)
	want = strings.Replace(want, "$0-0\n\tPCALIGN $16\n", "$0-0\n\tPCALIGN $16\n"+sixteen+sixteen, 1)
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestTransformRefuses(t *testing.T) {
	for _, c := range []struct {
		ops  []Op
		want string
	}{
		{[]Op{{OpFront, "f", 8}}, "multiple of 16"},
		{[]Op{{OpFront, "nosuch", 16}}, "found 0 times"},
		{[]Op{{OpShift, "nosuch", 32}}, "found 0 times"},
		{[]Op{{OpShift, "f", 0}}, "above 0"},
	} {
		dir := writeAsm(t, map[string]string{"a_amd64.s": twoFuncs})
		if err := Transform(dir, c.ops); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err %v, want %q", c.ops, err, c.want)
		}
	}
	// a function in two files
	dir := writeAsm(t, map[string]string{"a_amd64.s": twoFuncs, "b_amd64.s": twoFuncs})
	if err := Transform(dir, []Op{{OpShift, "f", 32}}); err == nil || !strings.Contains(err.Error(), "found 2 times") {
		t.Errorf("err %v", err)
	}
}

func TestMakeOverlayLeavesTheTreeAlone(t *testing.T) {
	src := writeAsm(t, map[string]string{"a_amd64.s": twoFuncs, "b_amd64.s": "TEXT ·h(SB), $0-0\n\tPCALIGN $16\n\tRET\n", "api.go": "package p\n"})
	work := filepath.Join(t.TempDir(), "work")
	ov, err := MakeOverlay(src, work, []Op{{OpShift, "h", 32}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Replace) != 1 || ov.Replace[filepath.Join(src, "b_amd64.s")] != filepath.Join(work, "b_amd64.s") {
		t.Errorf("overlay %v", ov.Replace)
	}
	if read(t, filepath.Join(src, "b_amd64.s")) != "TEXT ·h(SB), $0-0\n\tPCALIGN $16\n\tRET\n" {
		t.Error("the tree changed")
	}
	if ov, err := MakeOverlay(src, work, nil); err != nil || len(ov.Replace) != 0 {
		t.Errorf("the formal overlay %v %v", ov.Replace, err)
	}
}

// TestTheGeneratedEngineTakesTheOps checks the generated engine of this tree
// against what Transform needs: every function ends with its RET, the loop
// of the virtual machine starts as the generator writes it and can take
// every front of the protocol, and the functions that bound the sections
// exist.
func TestTheGeneratedEngineTakesTheOps(t *testing.T) {
	src := filepath.Join("..", "..", "internal", "csqlite")
	names, err := EngineFuncs(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{StepFunc, VMFunc} {
		if !names[f] {
			t.Errorf("no function %s in the generated engine", f)
		}
	}
	files, err := AsmFiles(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		s := read(t, f)
		starts := textLine.FindAllStringSubmatchIndex(s, -1)
		for i, st := range starts {
			end := len(s)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			fn := strings.TrimRight(s[st[0]:end], "\n")
			if last := fn[strings.LastIndex(fn, "\n")+1:]; strings.TrimSpace(last) != "RET" {
				t.Errorf("%s: %s ends with %q, not its RET", filepath.Base(f), s[st[2]:st[3]], last)
			}
		}
	}
	for _, front := range []int{16, 32, 48} {
		work := filepath.Join(t.TempDir(), "work")
		if _, err := MakeOverlay(src, work, []Op{{OpFront, VMFunc, front}, {OpShift, VMFunc, 32 - front%32}}); err != nil {
			t.Errorf("front %d: %v", front, err)
		}
	}
}
