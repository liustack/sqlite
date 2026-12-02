// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeTree is a checkout whose generated engine has the functions of
// formalLayout.
func fakeTree(t *testing.T) string {
	t.Helper()
	tree := t.TempDir()
	src := filepath.Join(tree, "internal", "csqlite")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "bench"), 0o755); err != nil {
		t.Fatal(err)
	}
	fn := func(name string) string {
		return "TEXT ·" + name + "(SB), $16-8\n\tNO_LOCAL_POINTERS\n\tPCALIGN $16\n\tQUAD $0x1\n\tRET\n\n"
	}
	files := map[string][]string{
		"engine_amd64.s":   {"goasm_chunked_memmove"},
		"libc_amd64.s":     {"memcmp"},
		"sqlite_0_amd64.s": {"sqlite3_exec", StepFunc, "sqlite3_column_type", VMFunc},
		"sqlite_1_amd64.s": {"sqlite3BtreeNext", "getCellInfo", "parserAddExprIdListTerm"},
	}
	for name, fns := range files {
		var b strings.Builder
		b.WriteString("#include \"textflag.h\"\n\n")
		for _, f := range fns {
			b.WriteString(fn(f))
		}
		if err := os.WriteFile(filepath.Join(src, name), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

// fakeBuild stands for go test -c: it writes the binary, and keeps the
// command and the moved files of its overlay.
type fakeBuild struct {
	cmds  []Cmd
	moved []map[string]string // base name of each replaced file: its text
}

func (f *fakeBuild) run(ctx context.Context, c Cmd) (string, error) {
	f.cmds = append(f.cmds, c)
	arg := func(name string) string { return c.Args[slices.Index(c.Args, name)+1] }
	var ov Overlay
	b, err := os.ReadFile(arg("-overlay"))
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(b, &ov); err != nil {
		return "", err
	}
	m := map[string]string{}
	for from, to := range ov.Replace {
		s, err := os.ReadFile(to)
		if err != nil {
			return "", err
		}
		m[filepath.Base(from)] = string(s)
	}
	f.moved = append(f.moved, m)
	return "", os.WriteFile(arg("-o"), []byte("ELF"), 0o755)
}

// layoutOfName reads a binary as built right at the position its name says,
// or at wrong when the name says that.
func layoutOfName(wrong map[string]Position) func(string, map[string]bool) (Layout, error) {
	return func(bin string, _ map[string]bool) (Layout, error) {
		name := strings.TrimSuffix(filepath.Base(bin), ".bin")
		_, pos, _ := strings.Cut(name, "@")
		p, err := ParsePosition(pos)
		if err != nil {
			return Layout{}, err
		}
		if w, ok := wrong[pos]; ok {
			p = w
		}
		return moved(p), nil
	}
}

func TestBuildMakesOneBinaryPerPosition(t *testing.T) {
	t.Cleanup(func() { readLayout = ReadLayout })
	readLayout = layoutOfName(nil)
	tree := fakeTree(t)
	out := filepath.Join(t.TempDir(), "bin")
	p := Protocol()
	f := &fakeBuild{}
	var log bytes.Buffer
	err := Build(context.Background(), BuildOptions{Side: "base", Tree: tree, Positions: []Position{p[5], p[0], p[10]}, Out: out}, f.run, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if len(f.cmds) != 3 {
		t.Fatalf("%d builds", len(f.cmds))
	}
	treeReal, _ := filepath.EvalSymlinks(tree)
	for i, want := range []Position{p[0], p[5], p[10]} {
		c := f.cmds[i]
		if bin := c.Args[slices.Index(c.Args, "-o")+1]; filepath.Base(bin) != BinName("base", want) {
			t.Errorf("build %d makes %s, want %s", i, filepath.Base(bin), BinName("base", want))
		}
		if c.Dir != filepath.Join(treeReal, "bench") || !slices.Contains(c.Args, "liustack") || c.Args[0] != "test" || c.Args[1] != "-c" || !slices.Contains(c.Env, "CGO_ENABLED=0") {
			t.Errorf("build %d: %+v", i, c)
		}
	}
	// The formal binary replaces nothing. Layout 5 puts its shifts after
	// the functions the formal binary gave, and its front in the loop.
	if len(f.moved[0]) != 0 {
		t.Errorf("the formal build replaced %v", f.moved[0])
	}
	m := f.moved[1]
	count := func(file, after string) int {
		s := m[file]
		i := strings.Index(s, after)
		if i < 0 {
			return -1
		}
		s = s[i+len(after):]
		n := 0
		for strings.HasPrefix(s, "\tBYTE $") {
			n++
			s = s[strings.Index(s, "\n")+1:]
		}
		return n
	}
	for _, c := range []struct {
		file, after string
		want        int
	}{
		{"engine_amd64.s", "QUAD $0x1\n\tRET\n", p[5].Shift[0]},
		{"sqlite_0_amd64.s", "TEXT ·sqlite3_exec(SB), $16-8\n\tNO_LOCAL_POINTERS\n\tPCALIGN $16\n\tQUAD $0x1\n\tRET\n", p[5].Shift[1]},
		{"sqlite_0_amd64.s", "TEXT ·sqlite3VdbeExec(SB), $16-8\n\tNO_LOCAL_POINTERS\n\tPCALIGN $16\n", p[5].Front},
		{"sqlite_1_amd64.s", "TEXT ·parserAddExprIdListTerm(SB), $16-8\n\tNO_LOCAL_POINTERS\n\tPCALIGN $16\n\tQUAD $0x1\n\tRET\n", p[5].Shift[3]},
	} {
		if got := count(c.file, c.after); got != c.want {
			t.Errorf("%s: %d bytes of NOP after %q, want %d", c.file, got, c.after, c.want)
		}
	}
	if s := m["sqlite_0_amd64.s"]; !strings.Contains(s, "\tQUAD $0x1\n\tRET\n"+nopLines(p[5].Shift[2])+"\n") {
		t.Errorf("no shift of %d after %s:\n%s", p[5].Shift[2], VMFunc, s)
	}
	if _, ok := m["libc_amd64.s"]; ok {
		t.Error("libc_amd64.s was replaced without a change")
	}
	b, err := os.ReadFile(filepath.Join(out, "layouts.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if rows := strings.Split(strings.TrimSpace(string(b)), "\n"); len(rows) != 4 || !strings.HasPrefix(rows[1], BinName("base", p[0])) {
		t.Errorf("layouts.tsv:\n%s", b)
	}
	if ents, _ := os.ReadDir(filepath.Join(out, ".work")); len(ents) != 0 {
		t.Errorf("the work files stay: %v", ents)
	}
	if !strings.Contains(log.String(), "the shifts go after goasm_chunked_memmove, sqlite3_exec, sqlite3VdbeExec, parserAddExprIdListTerm") {
		t.Errorf("log:\n%s", log.String())
	}
}

func TestBuildStopsAtAWrongLanding(t *testing.T) {
	t.Cleanup(func() { readLayout = ReadLayout })
	p := Protocol()
	readLayout = layoutOfName(map[string]Position{p[3].String(): p[4]})
	out := filepath.Join(t.TempDir(), "bin")
	f := &fakeBuild{}
	err := Build(context.Background(), BuildOptions{Side: "new", Tree: fakeTree(t), Positions: []Position{p[3]}, Out: out}, f.run, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), BinName("new", p[3])) {
		t.Fatalf("err %v", err)
	}
	// Without the formal layout in the set, its binary is built to read
	// the others against and kept out of the binaries to time.
	if len(f.cmds) != 2 || !strings.HasSuffix(f.cmds[0].Args[slices.Index(f.cmds[0].Args, "-o")+1], filepath.Join(".work", "new@0.0.0.0.0.bin")) {
		t.Errorf("builds %v", f.cmds)
	}
	if names, _ := Sorted(out); len(names) != 1 {
		t.Errorf("binaries %v", names)
	}
}

func TestBuildCheck(t *testing.T) {
	for name, o := range map[string]BuildOptions{
		"side":     {Side: "a b", Out: "x"},
		"out":      {Side: "a"},
		"position": {Side: "a", Out: "x", Positions: []Position{{Front: 8}}},
	} {
		if err := o.Check(); err == nil {
			t.Errorf("%s: %+v accepted", name, o)
		}
	}
	o := BuildOptions{Side: "a", Out: "x"}
	o.Defaults()
	if err := o.Check(); err != nil || len(o.Positions) != 16 || o.Tags != "liustack" || o.Pkg != "bench" {
		t.Errorf("defaults %+v %v", o, err)
	}
	if got := fmt.Sprint(o.BuildArgs("ov.json", "b")); got != "[test -c -tags liustack -overlay ov.json -o b .]" {
		t.Errorf("args %s", got)
	}
}
