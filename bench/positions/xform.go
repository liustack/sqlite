// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// OpKind is what an Op does.
type OpKind int

const (
	// OpShift puts N bytes of NOP after the last instruction of Func, where
	// they never run, so every function after it moves.
	OpShift OpKind = iota
	// OpFront puts N bytes of NOP at the start of the body of Func, right
	// after its PCALIGN. They run once per call and move the body, with the
	// data after its code, within the function.
	OpFront
)

// Op is one change Transform makes to the generated assembly.
type Op struct {
	Kind OpKind
	Func string
	N    int
}

func (o Op) String() string {
	if o.Kind == OpFront {
		return fmt.Sprintf("front:%s:%d", o.Func, o.N)
	}
	return fmt.Sprintf("shift:%s:%d", o.Func, o.N)
}

// nops are the multi-byte no-ops of 1 to 8 bytes, as the Intel and AMD
// manuals give them.
var nops = [][]byte{
	1: {0x90},
	2: {0x66, 0x90},
	3: {0x0f, 0x1f, 0x00},
	4: {0x0f, 0x1f, 0x40, 0x00},
	5: {0x0f, 0x1f, 0x44, 0x00, 0x00},
	6: {0x66, 0x0f, 0x1f, 0x44, 0x00, 0x00},
	7: {0x0f, 0x1f, 0x80, 0, 0, 0, 0},
	8: {0x0f, 0x1f, 0x84, 0, 0, 0, 0, 0},
}

// nopLines writes n bytes of no-ops as BYTE lines, in no-ops of 8 bytes and
// one shorter one at the end.
func nopLines(n int) string {
	var b strings.Builder
	for n > 0 {
		k := min(n, 8)
		for _, x := range nops[k] {
			fmt.Fprintf(&b, "\tBYTE $0x%02x\n", x)
		}
		n -= k
	}
	return b.String()
}

// head matches the start of function name as the generator writes it: its
// TEXT line, a NO_LOCAL_POINTERS line, the block "#ifdef GOOS_windows ...
// #endif" with the room check of windows/amd64 (its lines indented), and the
// PCALIGN of the body. Lines of the block must be indented, so a match never
// runs on into the next function.
func head(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^TEXT ·` + regexp.QuoteMeta(name) + `\(SB\).*\n(?:[ \t]*NO_LOCAL_POINTERS\n)?(?:#ifdef [^\n]*\n(?:[ \t][^\n]*\n)*#endif\n)?[ \t]*PCALIGN \$\d+\n`)
}

var textLine = regexp.MustCompile(`(?m)^TEXT ·([A-Za-z0-9_$.]+)\(SB\)`)

// AsmFiles lists the generated amd64 assembly of dir, sorted.
func AsmFiles(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_amd64.s"))
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

// EngineFuncs returns the names of the functions of the generated assembly
// in dir (internal/csqlite of a tree).
func EngineFuncs(dir string) (map[string]bool, error) {
	files, err := AsmFiles(dir)
	if err != nil {
		return nil, err
	}
	m := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, sm := range textLine.FindAllSubmatch(b, -1) {
			m[string(sm[1])] = true
		}
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("no generated amd64 assembly in %s", dir)
	}
	return m, nil
}

// Transform applies the ops to the *_amd64.s files of dir, in place: run it
// on a copy, never on the files of a tree. Each op must find its function
// exactly once.
func Transform(dir string, ops []Op) error {
	files, err := AsmFiles(dir)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.N <= 0 {
			return fmt.Errorf("%s: want a size above 0", op)
		}
		hit := 0
		for _, p := range files {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s := string(b)
			var out string
			var ok bool
			switch op.Kind {
			case OpShift:
				out, ok, err = padAfter(s, op.Func, op.N)
			case OpFront:
				out, ok, err = padFront(s, op.Func, op.N)
			default:
				return fmt.Errorf("unknown op %d", op.Kind)
			}
			if err != nil {
				return fmt.Errorf("%s: %s: %w", op, filepath.Base(p), err)
			}
			if !ok {
				continue
			}
			hit++
			if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
				return err
			}
		}
		if hit != 1 {
			return fmt.Errorf("%s: function %s found %d times", op, op.Func, hit)
		}
	}
	return nil
}

// padAfter puts n bytes of NOP at the end of function name in the text s of
// one file, after its last instruction, which must be its RET: the
// generator gives each function one RET at its end, and bytes put in the
// middle of the code would move the targets of its jumps.
func padAfter(s, name string, n int) (string, bool, error) {
	starts := textLine.FindAllStringSubmatchIndex(s, -1)
	for i, st := range starts {
		if s[st[2]:st[3]] != name {
			continue
		}
		end := len(s)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		fn := strings.TrimRight(s[st[0]:end], "\n")
		last := fn[strings.LastIndex(fn, "\n")+1:]
		if strings.TrimSpace(last) != "RET" {
			return "", false, fmt.Errorf("%s does not end with its RET but with %q", name, last)
		}
		k := st[0] + len(fn)
		return s[:k] + "\n" + nopLines(n) + strings.TrimPrefix(s[k:], "\n"), true, nil
	}
	return s, false, nil
}

// padFront puts n bytes of NOP after the PCALIGN at the start of the body of
// function name, which run once per call. The data after the code of the
// function moves with the body, and the generator put it on 16 bytes
// counted from the start of the function, so n must be a multiple of 16.
func padFront(s, name string, n int) (string, bool, error) {
	m := head(name).FindStringIndex(s)
	if m == nil {
		if textLine.MatchString(s) && strings.Contains(s, "TEXT ·"+name+"(SB)") {
			return "", false, fmt.Errorf("the start of %s is not as the generator writes it: no PCALIGN after its TEXT line", name)
		}
		return s, false, nil
	}
	if n%16 != 0 {
		return "", false, fmt.Errorf("a front of %d bytes would move the data of %s off the 16 bytes it is on: use a multiple of 16", n, name)
	}
	return s[:m[1]] + nopLines(n) + s[m[1]:], true, nil
}
