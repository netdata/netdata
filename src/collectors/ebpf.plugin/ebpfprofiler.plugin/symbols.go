// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"debug/elf"
	"io"
	"slices"
	"sort"
	"sync"

	"github.com/ianlancetaylor/demangle"
	"go.opentelemetry.io/ebpf-profiler/reporter"
)

// maxSymbols bounds the function symbols kept in memory, over all
// executables (about 60 bytes each with the name). Executables reported
// after the budget is spent keep `file+0xaddress` frame names.
const maxSymbols = 2_000_000

// symbolizer names native (C, C++, Rust, ...) frames. The engine reports each
// executable and library once, while its process is alive; the ELF function
// symbols are then loaded in the background and kept. Binaries without
// symbols stay as `file+0xaddress`. C++ and Rust names are demangled.
type symbolizer struct {
	mu     sync.RWMutex
	tables map[string]symbolTable // by file ID; nil value: loading or no symbols
	budget int                    // symbols that can still be loaded
	full   bool                   // the budget ran out, logged once
}

type symbolTable []elfSymbol // sorted by addr

type elfSymbol struct {
	addr, size uint64
	name       string
}

func newSymbolizer(budget int) *symbolizer {
	return &symbolizer{tables: map[string]symbolTable{}, budget: budget}
}

// ReportExecutable implements reporter.ExecutableReporter.
func (s *symbolizer) ReportExecutable(md *reporter.ExecutableMetadata) {
	id := md.MappingFile.Value().FileID.StringNoQuotes()
	s.mu.Lock()
	if _, seen := s.tables[id]; seen || s.budget <= 0 {
		s.mu.Unlock()
		return
	}
	s.tables[id] = nil
	s.mu.Unlock()

	// Open now, while the process (and a container's filesystem) still exists.
	f, err := md.Process.OpenMappingFile(md.Mapping)
	if err != nil {
		return
	}
	go func() {
		defer f.Close()
		s.store(id, readSymbols(f))
	}()
}

// store keeps a loaded table if the budget allows it.
func (s *symbolizer) store(id string, table symbolTable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(table) > s.budget {
		if !s.full {
			s.full = true
			logf("symbol budget of %d functions is spent; frames of executables seen from now on stay unnamed", maxSymbols)
		}
		s.budget = 0
		return
	}
	s.budget -= len(table)
	s.tables[id] = table
}

func (s *symbolizer) lookup(fileID string, addr uint64) (string, bool) {
	s.mu.RLock()
	table := s.tables[fileID]
	s.mu.RUnlock()
	return table.lookup(addr)
}

// readSymbols returns the function symbols of an ELF file, from .symtab when
// present, otherwise from .dynsym (exported functions only).
func readSymbols(r io.ReaderAt) symbolTable {
	ef, err := elf.NewFile(r)
	if err != nil {
		return nil
	}
	defer ef.Close()
	syms, err := ef.Symbols()
	if err != nil || len(syms) == 0 {
		syms, _ = ef.DynamicSymbols()
	}
	return newSymbolTable(syms)
}

func newSymbolTable(syms []elf.Symbol) symbolTable {
	var table symbolTable
	for _, sym := range syms {
		if elf.ST_TYPE(sym.Info) == elf.STT_FUNC && sym.Value != 0 && sym.Name != "" {
			// Filter returns the name unchanged when it is not a mangled one.
			name := demangle.Filter(sym.Name, demangle.NoParams)
			table = append(table, elfSymbol{addr: sym.Value, size: sym.Size, name: name})
		}
	}
	slices.SortFunc(table, func(a, b elfSymbol) int {
		switch {
		case a.addr < b.addr:
			return -1
		case a.addr > b.addr:
			return 1
		}
		return 0
	})
	return table
}

// lookup finds the function containing addr. A symbol without a size covers
// everything up to the next symbol.
func (t symbolTable) lookup(addr uint64) (string, bool) {
	i := sort.Search(len(t), func(i int) bool { return t[i].addr > addr }) - 1
	if i < 0 {
		return "", false
	}
	if sym := t[i]; sym.size == 0 || addr < sym.addr+sym.size {
		return sym.name, true
	}
	return "", false
}
