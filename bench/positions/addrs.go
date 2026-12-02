// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"bytes"
	"cmp"
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// EnginePkg is the package of the generated engine, as its symbols start.
const EnginePkg = "github.com/liustack/sqlite/internal/csqlite."

// Sym is a function of a binary.
type Sym struct {
	Name   string // the bare name of an engine function, the full name of any other
	Addr   uint64
	Engine bool // a function of the generated assembly
}

// Layout is where the code landed in one binary.
type Layout struct {
	Syms   []Sym  // every function of the text whose name no other function has, by address
	VM     uint64 // the start of VMFunc
	VMBody uint64 // the first instruction of its body, after the NOPs that follow its PCALIGN
	Rodata uint64 // the start of the engine's read-only data (engine_rodata)
}

// addr returns the address of the function name, or 0.
func (l Layout) addr(name string) uint64 {
	for _, s := range l.Syms {
		if s.Name == name {
			return s.Addr
		}
	}
	return 0
}

// ReadLayout reads the functions of the amd64 ELF binary bin. engine names
// the functions of the generated assembly (EngineFuncs).
func ReadLayout(bin string, engine map[string]bool) (Layout, error) {
	f, err := elf.Open(bin)
	if err != nil {
		return Layout{}, err
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		return Layout{}, err
	}
	text := f.Section(".text")
	if text == nil {
		return Layout{}, fmt.Errorf("%s: no .text", bin)
	}
	var l Layout
	count := map[string]int{}
	var all []Sym
	for _, s := range syms {
		if s.Name == EnginePkg+"engine_rodata" {
			l.Rodata = s.Value
		}
		if elf.ST_TYPE(s.Info) != elf.STT_FUNC || s.Value < text.Addr || s.Value >= text.Addr+text.Size {
			continue
		}
		name, eng := s.Name, false
		if bare, ok := strings.CutPrefix(name, EnginePkg); ok {
			bare = strings.TrimSuffix(bare, ".abi0")
			if engine[bare] {
				name, eng = bare, true
			}
		}
		count[name]++
		all = append(all, Sym{name, s.Value, eng})
	}
	for _, s := range all {
		if count[s.Name] == 1 {
			l.Syms = append(l.Syms, s)
		}
	}
	slices.SortFunc(l.Syms, func(a, b Sym) int { return cmp.Compare(a.Addr, b.Addr) })
	if l.VM = l.addr(VMFunc); l.VM == 0 {
		return Layout{}, fmt.Errorf("%s: no function %s", bin, VMFunc)
	}
	data, err := text.Data()
	if err != nil {
		return Layout{}, err
	}
	code := data[l.VM-text.Addr:]
	body, err := bodyStart(code[:min(len(code), 4096)])
	if err != nil {
		return Layout{}, fmt.Errorf("%s: %s: %w", bin, VMFunc, err)
	}
	l.VMBody = l.VM + body
	return l, nil
}

// skipNops returns how many bytes of no-ops code starts with, in the
// encodings of Transform and of the Go assembler's PCALIGN.
func skipNops(code []byte) int {
	i := 0
	for i < len(code) {
		if bytes.HasPrefix(code[i:], nop9) {
			i += len(nop9)
			continue
		}
		n := 0
		for k := 8; k >= 1; k-- {
			if bytes.HasPrefix(code[i:], nops[k]) {
				n = k
				break
			}
		}
		if n == 0 {
			return i
		}
		i += n
	}
	return i
}

// nop9 is the longest no-op the Go assembler pads a PCALIGN with (fillnop in
// cmd/internal/obj/x86).
var nop9 = []byte{0x66, 0x0f, 0x1f, 0x84, 0, 0, 0, 0, 0}

// bodyStart returns the offset of the body in the code of a function: the
// first instruction after the NOPs that follow its frame set-up, which the
// Go assembler ends with SUBQ $n, SP before the PCALIGN of the body.
func bodyStart(code []byte) (uint64, error) {
	for i := 0; i+4 <= len(code) && i < 64; i++ {
		// SUBQ $imm8, SP (48 83 ec ib) or SUBQ $imm32, SP (48 81 ec id)
		if code[i] == 0x48 && code[i+2] == 0xec && (code[i+1] == 0x83 || code[i+1] == 0x81) {
			end := i + 4
			if code[i+1] == 0x81 {
				end = i + 7
			}
			if end > len(code) {
				break
			}
			return uint64(end + skipNops(code[end:])), nil
		}
	}
	return 0, fmt.Errorf("no SUBQ of SP in the first 64 bytes, so no frame set-up to find the body after")
}

// Sections are the functions that bound the sections of a binary, read from
// its formal layout.
type Sections struct {
	Pads  Pads   // the functions the shifts go after
	First uint64 // the address of Pads[0], the first engine function
	Step  uint64 // the address of StepFunc
	Last  uint64 // the address of Pads[3], the last engine function
}

// FindSections reads the bounds of the sections from the formal layout.
func FindSections(formal Layout) (Sections, error) {
	var s Sections
	var engine []Sym
	for _, x := range formal.Syms {
		if x.Engine {
			engine = append(engine, x)
		}
	}
	if len(engine) == 0 {
		return s, fmt.Errorf("no function of the generated engine in the binary")
	}
	first, last := engine[0], engine[len(engine)-1]
	s.First, s.Last = first.Addr, last.Addr
	s.Pads[0], s.Pads[2], s.Pads[3] = first.Name, VMFunc, last.Name
	i := slices.IndexFunc(formal.Syms, func(x Sym) bool { return x.Name == StepFunc })
	if i < 0 {
		return s, fmt.Errorf("no function %s in the binary", StepFunc)
	}
	s.Step = formal.Syms[i].Addr
	before := formal.Syms[i-1]
	if !before.Engine {
		return s, fmt.Errorf("the function before %s is %s, not one of the engine, so no shift can go after it", StepFunc, before.Name)
	}
	s.Pads[1] = before.Name
	if !(s.First < before.Addr && s.Step < formal.VM && formal.VM < s.Last) {
		return s, fmt.Errorf("the engine is not in the order the sections need: %s at %#x, %s at %#x, %s at %#x, %s at %#x, %s at %#x",
			first.Name, s.First, before.Name, before.Addr, StepFunc, s.Step, VMFunc, formal.VM, last.Name, s.Last)
	}
	return s, nil
}

// Section returns the section of a function at addr in the formal binary:
// -1 when it does not move, else the index into Position.Moves.
func (s Sections) Section(addr uint64, vm uint64) int {
	switch {
	case addr <= s.First:
		return -1
	case addr < s.Step:
		return 0
	case addr <= vm:
		return 1
	case addr <= s.Last:
		return 2
	}
	return 3
}

// CheckLayout reports how a binary at p did not land where p puts the code,
// against the formal binary of the same side: every function up to the first
// engine function stays, every other one moves by exactly the move of its
// section, and the body of VMFunc sits Front bytes later in its function.
// The read-only data of the engine moves by whole pages at most. A function
// that the formal binary has and the binary does not, or that two symbols
// share, is a failure: the layout cannot be read.
func CheckLayout(formal, l Layout, p Position) error {
	sec, err := FindSections(formal)
	if err != nil {
		return err
	}
	moves := p.Moves()
	at := map[string]uint64{}
	for _, x := range l.Syms {
		at[x.Name] = x.Addr
	}
	var counted [NumShifts + 1]int
	for _, x := range formal.Syms {
		k := sec.Section(x.Addr, formal.VM)
		want := int64(0)
		if k >= 0 {
			want = int64(moves[k])
		}
		counted[k+1]++
		a, ok := at[x.Name]
		if !ok {
			return fmt.Errorf("position %s: no function %s, which the formal binary has", p, x.Name)
		}
		if got := int64(a) - int64(x.Addr); got != want {
			where := "before the engine"
			if k >= 0 {
				where = "in section " + SectionNames[k]
			}
			return fmt.Errorf("position %s: %s, %s, moved by %d bytes, want %d", p, x.Name, where, got, want)
		}
	}
	for k := range NumShifts {
		if counted[k+1] == 0 {
			return fmt.Errorf("position %s: no function in section %s to check", p, SectionNames[k])
		}
	}
	if got, want := int64(l.VMBody)-int64(l.VM), int64(formal.VMBody)-int64(formal.VM)+int64(p.Front); got != want {
		return fmt.Errorf("position %s: the body of %s is %d bytes into it, want %d (formal plus the front of %d)", p, VMFunc, got, want, p.Front)
	}
	if d := int64(l.Rodata) - int64(formal.Rodata); formal.Rodata == 0 || d%4096 != 0 {
		return fmt.Errorf("position %s: the engine's data moved by %d bytes, not by whole pages", p, d)
	}
	return nil
}

// LayoutHeader is the first line of the layouts file.
func LayoutHeader() string {
	cols := []string{"binary", "sha256", "vm_body", "vm_body%128", "vm_body%4096"}
	for _, n := range SectionNames {
		cols = append(cols, n+"_move")
	}
	return strings.Join(cols, "\t")
}

// LayoutRow is the line of the layouts file of one binary, with the SHA-256
// of the file and how far each section moved from the formal binary.
func LayoutRow(name, hash string, l Layout, moves [NumShifts]int) string {
	cols := []string{name, hash, fmt.Sprintf("%#x", l.VMBody), fmt.Sprint(l.VMBody % 128), fmt.Sprint(l.VMBody % 4096)}
	for _, m := range moves {
		cols = append(cols, fmt.Sprint(m))
	}
	return strings.Join(cols, "\t")
}

// WriteLayout puts the row of the binary name in the layouts file of dir, in
// place of the row it had: a binary that is built again has one row, of the
// file now there.
func WriteLayout(dir, name, row string) error {
	path := filepath.Join(dir, "layouts.tsv")
	lines := []string{LayoutHeader()}
	b, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return err
	default:
		old := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		if old[0] != LayoutHeader() {
			return fmt.Errorf("%s has other columns: move it away", path)
		}
		for _, line := range old[1:] {
			if n, _, _ := strings.Cut(line, "\t"); n != name {
				lines = append(lines, line)
			}
		}
	}
	lines = append(lines, row)
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}
