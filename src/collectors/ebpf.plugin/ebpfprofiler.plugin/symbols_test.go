// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/ebpf-profiler/libpf"
)

type testSymbol struct {
	name       string
	addr, size uint64
}

// tableOf builds a symbol table with its names in memory, the way the ELF
// reader does.
func tableOf(syms ...testSymbol) *symbolTable {
	strtab := []byte{0}
	var entries []symbolEntry
	for _, sym := range syms {
		entries = append(entries, symbolEntry{addr: sym.addr, size: uint32(sym.size), nameOff: uint32(len(strtab))})
		strtab = append(strtab, sym.name...)
		strtab = append(strtab, 0)
	}
	return buildSymbolTable(entries, strtab)
}

func (t *symbolTable) lookup(addr uint64) (string, bool) {
	i, ok := t.find(addr)
	if !ok {
		return "", false
	}
	return t.name(i, nil, nil), true
}

// symbolsOf lists the functions of a table; file is where its names are
// when they are not in memory.
func symbolsOf(t *symbolTable, file io.ReaderAt) []testSymbol {
	if t == nil {
		return nil
	}
	var out []testSymbol
	for i := range t.addrs {
		out = append(out, testSymbol{t.name(i, file, make([]byte, 64)), t.addrs[i], uint64(t.sizes[i])})
	}
	return out
}

func TestSymbolTableFind(t *testing.T) {
	table := tableOf(
		testSymbol{"second", 0x2000, 0x10},
		testSymbol{"first", 0x1000, 0x100},
		testSymbol{"first_alias", 0x1000, 0x100},
		testSymbol{"unsized", 0x3000, 0},
	)

	type result struct {
		name string
		ok   bool
	}
	tests := map[string]struct {
		table *symbolTable
		addr  uint64
		want  result
	}{
		"before the first symbol":       {table, 0x0fff, result{"", false}},
		"start of a function":           {table, 0x1000, result{"first", true}},
		"inside a function":             {table, 0x10ff, result{"first", true}},
		"gap after a sized function":    {table, 0x1100, result{"", false}},
		"sized function":                {table, 0x2008, result{"second", true}},
		"start of an unsized function":  {table, 0x3000, result{"unsized", true}},
		"unsized function runs to next": {table, 0x3fff, result{"unsized", true}},
		"far past the last symbol":      {table, 0xffff_ffff, result{"unsized", true}},
		"no table":                      {nil, 0x1000, result{"", false}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			n, ok := tc.table.lookup(tc.addr)
			assert.Equal(t, tc.want, result{n, ok})
		})
	}
}

func TestBuildSymbolTable(t *testing.T) {
	tests := map[string]struct {
		syms []testSymbol
		want *symbolTable
	}{
		"no symbols give no table": {nil, nil},
		"sorted by address, one name per address": {
			[]testSymbol{{"bb", 0x20, 2}, {"a", 0x10, 1}, {"alias", 0x10, 1}, {"ccc", 0x30, 0}},
			&symbolTable{
				addrs:   []uint64{0x10, 0x20, 0x30},
				sizes:   []uint32{1, 2, 0},
				nameOff: []uint32{0, 2, 5},
				names:   "a\x00bb\x00ccc\x00",
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := tableOf(tc.syms...)
			assert.Equal(t, tc.want, got)
			if tc.want != nil {
				assert.Equal(t, 3*16+9+symbolTableOverhead, got.bytes())
			}
		})
	}
}

// elfSym is one Elf64_Sym of a synthetic ELF file.
type elfSym struct {
	name  string
	info  elf.SymType
	shndx uint16
	addr  uint64
	size  uint64
}

// elfFile builds a 64-bit little-endian ELF file with only a symbol table of
// the given section type and its string table.
func elfFile(t *testing.T, kind elf.SectionType, class elf.Class, syms []elfSym) []byte {
	t.Helper()
	strtab := []byte{0}
	symtab := make([]byte, elf64SymSize) // the null symbol
	for _, sym := range syms {
		entry := make([]byte, elf64SymSize)
		if sym.name != "" { // the empty name is at offset 0
			binary.LittleEndian.PutUint32(entry[0:], uint32(len(strtab)))
		}
		entry[4] = byte(sym.info)
		binary.LittleEndian.PutUint16(entry[6:], sym.shndx)
		binary.LittleEndian.PutUint64(entry[8:], sym.addr)
		binary.LittleEndian.PutUint64(entry[16:], sym.size)
		symtab = append(symtab, entry...)
		if sym.name != "" {
			strtab = append(strtab, sym.name...)
			strtab = append(strtab, 0)
		}
	}
	shstrtab := []byte("\x00.symtab\x00.strtab\x00.shstrtab\x00")

	const headerSize, sectionHeaderSize = 64, 64
	symtabOff := uint64(headerSize)
	strtabOff := symtabOff + uint64(len(symtab))
	shstrtabOff := strtabOff + uint64(len(strtab))
	shoff := shstrtabOff + uint64(len(shstrtab))

	var out bytes.Buffer
	write := func(v any) { require.NoError(t, binary.Write(&out, binary.LittleEndian, v)) }
	write(elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(class), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(elf.ET_DYN),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shoff,
		Ehsize:    headerSize,
		Shentsize: sectionHeaderSize,
		Shnum:     4,
		Shstrndx:  3,
	})
	out.Write(symtab)
	out.Write(strtab)
	out.Write(shstrtab)
	write(elf.Section64{})
	write(elf.Section64{Name: 1, Type: uint32(kind), Off: symtabOff, Size: uint64(len(symtab)), Link: 2, Entsize: elf64SymSize})
	write(elf.Section64{Name: 9, Type: uint32(elf.SHT_STRTAB), Off: strtabOff, Size: uint64(len(strtab))})
	write(elf.Section64{Name: 17, Type: uint32(elf.SHT_STRTAB), Off: shstrtabOff, Size: uint64(len(shstrtab))})
	return out.Bytes()
}

func TestReadSymbols(t *testing.T) {
	syms := []elfSym{
		{"function_b", elf.STT_FUNC, 1, 0x2000, 0x20},
		{"a_variable", elf.STT_OBJECT, 1, 0x4000, 8},
		{"function_a", elf.STT_FUNC, 1, 0x1000, 0x10},
		{"imported", elf.STT_FUNC, uint16(elf.SHN_UNDEF), 0, 0},
		{"", elf.STT_FUNC, 1, 0x5000, 1},
	}
	want := []testSymbol{{"function_a", 0x1000, 0x10}, {"function_b", 0x2000, 0x20}}
	symtab := elfFile(t, elf.SHT_SYMTAB, elf.ELFCLASS64, syms)

	tests := map[string]struct {
		file      []byte
		maxRaw    int
		keepNames bool
		want      []testSymbol
		wantBytes int // memory of the table
		wantErr   bool
	}{
		"symbol table, names in the file": {
			file: symtab, maxRaw: 1 << 20,
			want: want, wantBytes: 2*16 + symbolTableOverhead,
		},
		"symbol table, names in memory": {
			file: symtab, maxRaw: 1 << 20, keepNames: true,
			want: want, wantBytes: 2*16 + 2*len("function_a\x00") + symbolTableOverhead,
		},
		"dynamic symbols only": {
			file: elfFile(t, elf.SHT_DYNSYM, elf.ELFCLASS64, syms), maxRaw: 1 << 20,
			want: want, wantBytes: 2*16 + symbolTableOverhead,
		},
		"no function symbols": {
			file: elfFile(t, elf.SHT_SYMTAB, elf.ELFCLASS64, syms[1:2]), maxRaw: 1 << 20,
		},
		"32-bit file": {
			file: elfFile(t, elf.SHT_SYMTAB, elf.ELFCLASS32, nil), maxRaw: 1 << 20,
		},
		"symbols larger than allowed": {
			file: symtab, maxRaw: 5 * elf64SymSize, wantErr: true,
		},
		"symbols and names larger than allowed": {
			file: symtab, maxRaw: 6*elf64SymSize + 8, keepNames: true, wantErr: true,
		},
		"not an ELF file": {
			file: []byte("#!/bin/sh\n"), maxRaw: 1 << 20, wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			file := bytes.NewReader(tc.file)
			got, err := readSymbols(file, tc.maxRaw, tc.keepNames)
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
			assert.Equal(t, tc.want, symbolsOf(got, file))
			assert.Equal(t, tc.wantBytes, got.bytes())
			if got != nil {
				assert.Equal(t, !tc.keepNames, got.inFile())
			}
		})
	}
}

// loadedSymbolizer returns a symbolizer that knows the given files and loads
// their tables on demand, counting the loads.
func loadedSymbolizer(budget int, tables map[string]*symbolTable) (*symbolizer, map[string]int) {
	sym := newSymbolizer(budget)
	loads := map[string]int{}
	for id := range tables {
		sym.files[id] = &symbolFile{source: fileSource{path: id}}
	}
	sym.load = func(source fileSource, _ libpf.FileID) (*symbolTable, error) {
		id := source.path
		loads[id]++
		if tables[id] == nil {
			return nil, errors.New("gone")
		}
		return tables[id], nil
	}
	return sym, loads
}

func TestSymbolizerBudget(t *testing.T) {
	table := func(name string) *symbolTable { return tableOf(testSymbol{name, 0x1000, 0x10}) }
	one := table("a").bytes()

	type step struct {
		batches int    // batches that start before the use
		use     string // file to ask the table of
		want    bool   // a table is returned
	}
	tests := map[string]struct {
		budget    int
		steps     []step
		wantLoads map[string]int
		wantUsed  int
	}{
		"a table is loaded once and kept": {
			budget:    2 * one,
			steps:     []step{{1, "a", true}, {1, "a", true}, {0, "a", true}},
			wantLoads: map[string]int{"a": 1},
			wantUsed:  one,
		},
		"an unknown file has no table": {
			budget:    2 * one,
			steps:     []step{{1, "unknown", false}},
			wantLoads: map[string]int{},
		},
		"a file that cannot be read is retried only later": {
			budget:    2 * one,
			steps:     []step{{1, "gone", false}, {1, "gone", false}, {symbolRetryBatches, "gone", false}},
			wantLoads: map[string]int{"gone": 2},
		},
		"the table used least recently makes room": {
			budget: 2 * one,
			steps: []step{
				{1, "a", true}, {0, "b", true},
				{1, "b", true},
				{symbolKeepBatches, "c", true}, // drops a
				{symbolKeepBatches, "a", true}, // drops b, loads a again
			},
			wantLoads: map[string]int{"a": 2, "b": 1, "c": 1},
			wantUsed:  2 * one,
		},
		"tables used in the last batches are not dropped": {
			budget: 2 * one,
			steps: []step{
				{1, "a", true}, {0, "b", true},
				{symbolKeepBatches - 1, "c", false},
				{1, "c", false}, // not read again so soon
				{0, "a", true}, {0, "b", true},
			},
			wantLoads: map[string]int{"a": 1, "b": 1, "c": 1},
			wantUsed:  2 * one,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sym, loads := loadedSymbolizer(tc.budget, map[string]*symbolTable{
				"a": table("a"), "b": table("b"), "c": table("c"), "gone": nil,
			})
			for i, st := range tc.steps {
				for range st.batches {
					sym.startBatch()
				}
				assert.Equal(t, st.want, sym.table(st.use) != nil, "step %d", i)
			}
			assert.Equal(t, tc.wantLoads, loads)
			assert.Equal(t, tc.wantUsed, sym.used)
		})
	}
}

func TestSymbolizerDropsIdleTables(t *testing.T) {
	sym, loads := loadedSymbolizer(1<<20, map[string]*symbolTable{
		"busy": tableOf(testSymbol{"a", 0x1000, 0x10}),
		"idle": tableOf(testSymbol{"b", 0x1000, 0x10}),
	})
	sym.startBatch()
	require.NotNil(t, sym.table("idle"))
	for i := 0; i < symbolIdleBatches+symbolSweepBatches; i++ {
		sym.startBatch()
		require.NotNil(t, sym.table("busy"))
	}

	assert.Equal(t, symbolsNotLoaded, sym.files["idle"].state)
	assert.Equal(t, sym.files["busy"].table.bytes(), sym.used)
	assert.Equal(t, uint64(1), sym.evicted.Load())
	// The idle table comes back when it is needed.
	assert.NotNil(t, sym.table("idle"))
	assert.Equal(t, map[string]int{"busy": 1, "idle": 2}, loads)
}

func TestSymbolizerStoreAhead(t *testing.T) {
	table := tableOf(testSymbol{"a", 0x1000, 0x10})
	tests := map[string]struct {
		budget    int
		wantState int
	}{
		"kept while half of the budget is free": {2 * table.bytes(), symbolsLoaded},
		"not kept beyond half of the budget":    {2*table.bytes() - 1, symbolsNotLoaded},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sym := newSymbolizer(tc.budget)
			f := &symbolFile{state: symbolsLoading}
			sym.files["f"] = f

			sym.store(f, table, nil, true)

			assert.Equal(t, tc.wantState, f.state)
			if f.state == symbolsNotLoaded {
				assert.Equal(t, uint64(0), f.retryAt, "it can be loaded on first use")
			}
		})
	}
}

func TestFileSourceOpen(t *testing.T) {
	// The test binary stands in for a reported executable.
	path, err := os.Executable()
	require.NoError(t, err)
	self, err := os.Open(path)
	require.NoError(t, err)
	defer self.Close()
	id, err := libpf.FileIDFromExecutableReader(self)
	require.NoError(t, err)

	tests := map[string]struct {
		source  fileSource
		id      libpf.FileID
		wantErr bool
	}{
		"through the root of the process": {fileSource{pid: os.Getpid(), path: path}, id, false},
		"through the path on the host":    {fileSource{pid: -1, path: path}, id, false},
		"another file at the path":        {fileSource{pid: os.Getpid(), path: path}, libpf.FileID{}, true},
		"no file at the path":             {fileSource{pid: -1, path: path + ".missing"}, id, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f, err := tc.source.open(tc.id)
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
			if f != nil {
				_ = f.Close()
			}
		})
	}
}
