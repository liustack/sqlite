// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Cmd is a command to run.
type Cmd struct {
	Dir  string
	Env  []string // K=V added to the environment of this process
	Name string
	Args []string
}

func (c Cmd) String() string { return strings.TrimSpace(c.Name + " " + strings.Join(c.Args, " ")) }

// Runner runs a command and returns its output (stdout and stderr). Tests
// give one that records the commands.
type Runner func(ctx context.Context, c Cmd) (string, error)

// Exec is the Runner that starts the process.
func Exec(ctx context.Context, c Cmd) (string, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("%s: %w", c, err)
	}
	return buf.String(), nil
}

// BuildOptions say which binaries to build.
type BuildOptions struct {
	Side      string     // label of the side, such as "base" or "new"
	Tree      string     // the liustack/sqlite checkout, with its engine generated in internal/csqlite
	Pkg       string     // the package whose test binary is built, relative to Tree (default bench)
	Tags      string     // build tags (default liustack)
	Positions []Position // the positions to build (default Protocol)
	Out       string     // folder of the binaries
}

// Defaults fills what is not set.
func (o *BuildOptions) Defaults() {
	if o.Tree == "" {
		o.Tree = "."
	}
	if o.Pkg == "" {
		o.Pkg = "bench"
	}
	if o.Tags == "" {
		o.Tags = "liustack"
	}
	if len(o.Positions) == 0 {
		o.Positions = Protocol()
	}
}

var sideRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Check reports why the options cannot be used.
func (o BuildOptions) Check() error {
	if !sideRe.MatchString(o.Side) {
		return fmt.Errorf("side %q: use letters, digits, _ and - only", o.Side)
	}
	if o.Out == "" {
		return fmt.Errorf("no output folder: pass -out")
	}
	for _, p := range o.Positions {
		if err := p.Check(); err != nil {
			return err
		}
	}
	return nil
}

// Overlay is the JSON file of go build -overlay.
type Overlay struct {
	Replace map[string]string
}

// MakeOverlay copies the generated amd64 assembly of src (internal/csqlite of
// a tree) to work, applies ops to the copies, and returns the overlay that
// puts the changed copies in place of the files of src. src is not touched.
func MakeOverlay(src, work string, ops []Op) (Overlay, error) {
	files, err := AsmFiles(src)
	if err != nil {
		return Overlay{}, err
	}
	if len(files) == 0 {
		return Overlay{}, fmt.Errorf("no generated amd64 assembly in %s", src)
	}
	if err := os.RemoveAll(work); err != nil {
		return Overlay{}, err
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return Overlay{}, err
	}
	orig := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return Overlay{}, err
		}
		orig[filepath.Base(f)] = b
		if err := os.WriteFile(filepath.Join(work, filepath.Base(f)), b, 0o644); err != nil {
			return Overlay{}, err
		}
	}
	if err := Transform(work, ops); err != nil {
		return Overlay{}, err
	}
	ov := Overlay{Replace: map[string]string{}}
	for name, b := range orig {
		moved, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			return Overlay{}, err
		}
		if !bytes.Equal(moved, b) {
			ov.Replace[filepath.Join(src, name)] = filepath.Join(work, name)
		}
	}
	if len(ops) > 0 && len(ov.Replace) == 0 {
		return Overlay{}, fmt.Errorf("%v changed no file", ops)
	}
	return ov, nil
}

// BuildArgs returns the go command line of one binary.
func (o BuildOptions) BuildArgs(overlay, bin string) []string {
	return []string{"test", "-c", "-tags", o.Tags, "-overlay", overlay, "-o", bin, "."}
}

// Build makes one binary per position in o.Out, the formal one first, checks
// that each landed where its position puts the code, and writes where it did
// to o.Out/layouts.tsv.
func Build(ctx context.Context, o BuildOptions, run Runner, log io.Writer) error {
	o.Defaults()
	if err := o.Check(); err != nil {
		return err
	}
	abs := func(p string) (string, error) {
		a, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(a)
	}
	tree, err := abs(o.Tree)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(o.Out, ".work"), 0o755); err != nil {
		return err
	}
	out, err := abs(o.Out)
	if err != nil {
		return err
	}
	src := filepath.Join(tree, "internal", "csqlite")
	engine, err := EngineFuncs(src)
	if err != nil {
		return err
	}
	positions := slices.Clone(o.Positions)
	formalBin := ""
	if i := slices.Index(positions, Formal); i >= 0 {
		positions = slices.Delete(positions, i, i+1)
	} else {
		// Built only to read the others against, it stays in .work.
		formalBin = filepath.Join(out, ".work", BinName(o.Side, Formal)+".bin")
	}
	positions = append([]Position{Formal}, positions...)
	var formal Layout
	var pads Pads
	for _, p := range positions {
		bin := filepath.Join(out, BinName(o.Side, p))
		if p == Formal && formalBin != "" {
			bin = formalBin
		}
		work := filepath.Join(out, ".work", BinName(o.Side, p))
		ops := p.Ops(pads)
		ov, err := MakeOverlay(src, work, ops)
		if err != nil {
			return fmt.Errorf("position %s: %w", p, err)
		}
		ovFile := work + ".overlay.json"
		b, err := json.MarshalIndent(ov, "", "\t")
		if err != nil {
			return err
		}
		if err := os.WriteFile(ovFile, b, 0o644); err != nil {
			return err
		}
		c := Cmd{Dir: filepath.Join(tree, o.Pkg), Env: []string{"CGO_ENABLED=0"}, Name: "go", Args: o.BuildArgs(ovFile, bin)}
		fmt.Fprintf(log, "+ %s\n", c)
		if out, err := run(ctx, c); err != nil {
			return fmt.Errorf("%w\n%s", err, out)
		}
		l, err := readLayout(bin, engine)
		if err != nil {
			return err
		}
		if p == Formal {
			formal = l
			sec, err := FindSections(formal)
			if err != nil {
				return fmt.Errorf("%s: %w", filepath.Base(bin), err)
			}
			pads = sec.Pads
			fmt.Fprintf(log, "the shifts go after %s\n", strings.Join(pads[:], ", "))
		} else if err := CheckLayout(formal, l, p); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(bin), err)
		}
		fmt.Fprintf(log, "built %s\n", filepath.Base(bin))
		if err := os.RemoveAll(work); err != nil {
			return err
		}
		if err := os.Remove(ovFile); err != nil {
			return err
		}
		if bin == formalBin {
			continue
		}
		h, err := HashFile(bin)
		if err != nil {
			return err
		}
		if err := WriteLayout(out, filepath.Base(bin), LayoutRow(filepath.Base(bin), h, l, p.Moves())); err != nil {
			return err
		}
	}
	return nil
}

// Sorted returns the names of the binaries in dir ("side@pos"), sorted.
func Sorted(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && strings.Contains(e.Name(), "@") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// readLayout is ReadLayout, which the tests of Build replace.
var readLayout = ReadLayout

// HashFile returns the SHA-256 of a file, in hex.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
