// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"
	"go.opentelemetry.io/ebpf-profiler/reporter"
)

const (
	// symbolIdleBatches is how many batches a symbol table stays in memory
	// without naming a frame (about ten minutes at the engine's 5 s interval).
	symbolIdleBatches = 120
	// symbolKeepBatches is how long a table that named a frame is safe from
	// making room for another one. Without it, executables that do not fit
	// together would be read again in every batch.
	symbolKeepBatches = 6
	// symbolRetryBatches is how long a file that could not be loaded, or did
	// not fit the budget, is left alone before the next attempt.
	symbolRetryBatches = 120
	// symbolSweepBatches is how often idle tables are looked for.
	symbolSweepBatches = 12
	// maxSymbolFiles bounds the executables remembered; the engine's own
	// cache of executables has the same size.
	maxSymbolFiles = 16384
	// eagerQueue bounds the files (open descriptors) waiting to be loaded.
	eagerQueue = 256
	// symbolTableOverhead is the fixed cost counted for one table.
	symbolTableOverhead = 256
	// elf64SymSize is the size of one Elf64_Sym.
	elf64SymSize = 24
)

// symbolTable holds the function symbols of one executable: parallel arrays
// sorted by address. Names take most of the space of a symbol table (long
// mangled C++ and Rust names), so they stay in the file and are read when a
// frame needs them, unless the file cannot be opened again later. Names are
// kept as they are in the file (mangled). A table is immutable once built.
type symbolTable struct {
	addrs   []uint64 // start address of each function, ascending
	sizes   []uint32 // size of each function; 0: up to the next one
	nameOff []uint32 // where each name starts: in names, or in the string table of the file
	names   string   // the names, each ended by a zero byte; empty when they stay in the file

	// Where the names are read from when they stay in the file.
	source     fileSource
	id         libpf.FileID
	strtabOff  uint64 // the string table in the file
	strtabSize uint64
}

// symbolEntry is a function symbol; nameOff is its name in the string table.
type symbolEntry struct {
	addr    uint64
	size    uint32
	nameOff uint32
}

// buildSymbolTable sorts the entries by address. Of several symbols at one
// address the first is kept. With a string table it copies the names out of
// it; without, the table keeps the offsets and reads the names from the file.
func buildSymbolTable(entries []symbolEntry, strtab []byte) *symbolTable {
	if len(entries) == 0 {
		return nil
	}
	slices.SortStableFunc(entries, func(a, b symbolEntry) int {
		switch {
		case a.addr < b.addr:
			return -1
		case a.addr > b.addr:
			return 1
		}
		return 0
	})
	entries = slices.CompactFunc(entries, func(a, b symbolEntry) bool { return a.addr == b.addr })

	t := &symbolTable{
		addrs:   make([]uint64, len(entries)),
		sizes:   make([]uint32, len(entries)),
		nameOff: make([]uint32, len(entries)),
	}
	var names strings.Builder
	if strtab != nil {
		total := 0
		for _, e := range entries {
			total += len(cString(strtab[min(uint64(e.nameOff), uint64(len(strtab))):])) + 1
		}
		names.Grow(total)
	}
	for i, e := range entries {
		t.addrs[i] = e.addr
		t.sizes[i] = e.size
		t.nameOff[i] = e.nameOff
		if strtab != nil {
			t.nameOff[i] = uint32(names.Len())
			names.Write(cString(strtab[min(uint64(e.nameOff), uint64(len(strtab))):]))
			names.WriteByte(0)
		}
	}
	t.names = names.String()
	return t
}

// cString returns b up to its first zero byte.
func cString(b []byte) []byte {
	if end := bytes.IndexByte(b, 0); end >= 0 {
		return b[:end]
	}
	return b
}

// bytes is the memory the table holds.
func (t *symbolTable) bytes() int {
	if t == nil {
		return 0
	}
	return len(t.addrs)*16 + len(t.names) + symbolTableOverhead
}

// find returns the index of the function containing addr. A symbol without a
// size covers everything up to the next symbol.
func (t *symbolTable) find(addr uint64) (int, bool) {
	if t == nil {
		return 0, false
	}
	i, exact := slices.BinarySearch(t.addrs, addr)
	if !exact {
		i--
	}
	if i < 0 {
		return 0, false
	}
	if size := uint64(t.sizes[i]); size != 0 && addr-t.addrs[i] >= size {
		return 0, false
	}
	return i, true
}

// inFile reports whether the names of the table have to be read from its file.
func (t *symbolTable) inFile() bool { return t.names == "" }

// name returns the name of function i as it is in the file. file is the
// executable, needed when the names stay in the file; buf is scratch space.
// A name longer than buf is cut.
func (t *symbolTable) name(i int, file io.ReaderAt, buf []byte) string {
	off := uint64(t.nameOff[i])
	if !t.inFile() {
		rest := t.names[min(off, uint64(len(t.names))):]
		if end := strings.IndexByte(rest, 0); end >= 0 {
			rest = rest[:end]
		}
		return rest
	}
	if file == nil || off >= t.strtabSize {
		return ""
	}
	buf = buf[:min(uint64(len(buf)), t.strtabSize-off)]
	n, _ := file.ReadAt(buf, int64(t.strtabOff+off))
	return string(cString(buf[:n]))
}

// readSymbols returns the function symbols of a 64-bit ELF file, from .symtab
// when it has functions, otherwise from .dynsym (exported functions only).
// With keepNames the names are copied into the table; otherwise the table
// refers to them in the file. Sections of more than maxRaw bytes are not
// read. It returns nil when the file has no function symbols.
func readSymbols(r io.ReaderAt, maxRaw int, keepNames bool) (*symbolTable, error) {
	ef, err := elf.NewFile(r)
	if err != nil {
		return nil, err
	}
	defer ef.Close()
	if ef.Class != elf.ELFCLASS64 {
		return nil, nil
	}
	for _, kind := range []elf.SectionType{elf.SHT_SYMTAB, elf.SHT_DYNSYM} {
		section := ef.SectionByType(kind)
		if section == nil || int(section.Link) >= len(ef.Sections) {
			continue
		}
		names := ef.Sections[section.Link]
		if names.Type != elf.SHT_STRTAB {
			continue
		}
		raw := section.Size
		if keepNames {
			raw += names.Size
		}
		if raw > uint64(maxRaw) {
			return nil, fmt.Errorf("symbol sections of %d bytes exceed the limit", raw)
		}
		symtab, err := section.Data()
		if err != nil {
			return nil, err
		}
		var strtab []byte
		if keepNames {
			if strtab, err = names.Data(); err != nil {
				return nil, err
			}
		}
		if table := buildSymbolTable(parseSymbols(ef, symtab), strtab); table != nil {
			table.strtabOff, table.strtabSize = names.Offset, names.Size
			return table, nil
		}
	}
	return nil, nil
}

// parseSymbols picks the defined, named function symbols out of a raw
// Elf64_Sym array.
func parseSymbols(ef *elf.File, symtab []byte) []symbolEntry {
	functions := 0
	for off := elf64SymSize; off+elf64SymSize <= len(symtab); off += elf64SymSize {
		if elf.ST_TYPE(symtab[off+4]) == elf.STT_FUNC {
			functions++
		}
	}
	entries := make([]symbolEntry, 0, functions)
	order := ef.ByteOrder
	// The first symbol is the null symbol.
	for off := elf64SymSize; off+elf64SymSize <= len(symtab); off += elf64SymSize {
		sym := symtab[off : off+elf64SymSize]
		if elf.ST_TYPE(sym[4]) != elf.STT_FUNC {
			continue
		}
		nameOff := order.Uint32(sym[0:4])
		addr := order.Uint64(sym[8:16])
		size := order.Uint64(sym[16:24])
		// Name offset 0 is the empty name.
		if addr == 0 || nameOff == 0 || elf.SectionIndex(order.Uint16(sym[6:8])) == elf.SHN_UNDEF {
			continue
		}
		entries = append(entries, symbolEntry{
			addr: addr, size: uint32(min(size, uint64(^uint32(0)))), nameOff: nameOff,
		})
	}
	return entries
}

// symbolizer provides the symbol tables that name native (C, C++, Rust, ...)
// frames. The engine reports each executable and library once. A table is
// loaded when a sample first needs it, kept while it is used, and dropped
// when it is idle or when the byte budget asks for room; it is loaded again
// on the next use. Binaries without symbols stay as `file+0xaddress`.
//
// A file can be opened later only through its process or through the same
// path on the host. Files of a process in another mount namespace (a
// container) are therefore loaded when they are reported, in the background
// and with their names, while there is room for them.
type symbolizer struct {
	budget int // bytes all tables together may hold

	mu      sync.Mutex
	files   map[string]*symbolFile // by file ID
	used    int                    // bytes held by the tables
	tick    uint64                 // batches seen
	full    bool                   // the budget rejected a table, logged once
	evicted atomic.Uint64          // tables dropped; tells holders to forget them

	mountNS string                                               // the plugin's mount namespace
	eager   chan eagerLoad                                       // files of other mount namespaces, opened
	load    func(fileSource, libpf.FileID) (*symbolTable, error) // replaced in tests
}

const (
	symbolsNotLoaded = iota
	symbolsLoading
	symbolsLoaded
)

type symbolFile struct {
	id      libpf.FileID
	source  fileSource
	state   int
	table   *symbolTable // nil when loaded and the file has no symbols
	lastUse uint64       // tick of the last batch that used the table
	used    bool         // the table named a frame since it was loaded
	retryAt uint64       // tick before which the file is not loaded again
}

// fileSource is how an executable can be opened after it was reported.
type fileSource struct {
	pid        int
	start, end uint64 // the mapping in the process
	path       string // as the process sees it
}

type eagerLoad struct {
	key  string
	file *symbolFile
	r    process.ReadAtCloser
}

func newSymbolizer(budgetBytes int) *symbolizer {
	s := &symbolizer{
		budget: budgetBytes,
		files:  map[string]*symbolFile{},
		eager:  make(chan eagerLoad, eagerQueue),
	}
	s.mountNS, _ = os.Readlink("/proc/self/ns/mnt")
	s.load = func(source fileSource, id libpf.FileID) (*symbolTable, error) {
		r, err := source.open(id)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		table, err := readSymbols(r, s.maxRaw(), false)
		if table != nil {
			table.source, table.id = source, id
		}
		return table, err
	}
	go func() {
		for job := range s.eager {
			// The file may be out of reach later: keep its names.
			table, err := readSymbols(job.r, s.maxRaw(), true)
			_ = job.r.Close()
			s.mu.Lock()
			if s.files[job.key] == job.file && job.file.state == symbolsLoading {
				s.store(job.file, table, err, true)
			}
			s.mu.Unlock()
		}
	}()
	return s
}

// maxRaw bounds the raw symbol sections read from one file: a file with more
// would not fit the budget once reduced to its functions.
func (s *symbolizer) maxRaw() int { return 2 * s.budget }

// forget drops a table whose file could not be opened for its names. The
// next use loads it again from where the file was last reported.
func (s *symbolizer) forget(table *symbolTable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if f.table == table && f.state == symbolsLoaded {
			s.drop(f)
			f.retryAt = s.tick + 1
			return
		}
	}
}

// ReportExecutable implements reporter.ExecutableReporter. It runs on the
// engine's process-tracking goroutine, so it only records the file.
func (s *symbolizer) ReportExecutable(md *reporter.ExecutableMetadata) {
	if md.Mapping == nil || md.Process == nil || !md.Mapping.IsFileBacked() {
		return
	}
	file := md.MappingFile.Value()
	key := file.FileID.StringNoQuotes()
	source := fileSource{
		pid:   int(md.Process.PID()),
		start: md.Mapping.Vaddr,
		end:   md.Mapping.Vaddr + md.Mapping.Length,
		path:  strings.Clone(md.Mapping.Path), // the engine reuses the buffer
	}

	s.mu.Lock()
	f := s.files[key]
	if f == nil {
		if len(s.files) >= maxSymbolFiles {
			s.forgetUnloaded()
		}
		f = &symbolFile{id: file.FileID}
		s.files[key] = f
	}
	f.source = source
	f.retryAt = 0
	wanted := f.state == symbolsNotLoaded
	s.mu.Unlock()

	if !wanted || s.sameMountNamespace(source.pid) {
		return
	}
	// Open now, while the process and its filesystem still exist.
	r, err := md.Process.OpenMappingFile(md.Mapping)
	if err != nil {
		return
	}
	s.mu.Lock()
	queued := false
	if f.state == symbolsNotLoaded {
		select {
		case s.eager <- eagerLoad{key: key, file: f, r: r}:
			f.state = symbolsLoading
			queued = true
		default: // the queue is full; the file is loaded on first use if it can be
		}
	}
	s.mu.Unlock()
	if !queued {
		_ = r.Close()
	}
}

func (s *symbolizer) sameMountNamespace(pid int) bool {
	ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", pid))
	return err == nil && ns == s.mountNS
}

// forgetUnloaded drops the files that hold no table. Called with mu held.
func (s *symbolizer) forgetUnloaded() {
	for key, f := range s.files {
		if f.state == symbolsNotLoaded {
			delete(s.files, key)
		}
	}
}

// startBatch is called once per batch of profiles, before its lookups.
func (s *symbolizer) startBatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tick++
	if s.tick%symbolSweepBatches != 0 {
		return
	}
	for _, f := range s.files {
		if f.state == symbolsLoaded && s.tick-f.lastUse > symbolIdleBatches {
			s.drop(f)
		}
	}
}

// table returns the symbol table of a file, loading it if it is not in
// memory. It returns nil when the file is unknown, has no symbols, cannot be
// opened or is being loaded. The table stays valid for the current batch.
func (s *symbolizer) table(fileID string) *symbolTable {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[fileID]
	if f == nil {
		return nil
	}
	if f.state == symbolsNotLoaded && s.tick >= f.retryAt {
		f.state = symbolsLoading
		source, id := f.source, f.id
		s.mu.Unlock()
		table, err := s.load(source, id)
		s.mu.Lock()
		s.store(f, table, err, false)
	}
	if f.state != symbolsLoaded {
		return nil
	}
	f.lastUse = s.tick
	f.used = true
	return f.table
}

// store keeps a loaded table if the budget allows it, dropping the tables
// used least recently to make room, but none used in the last batches. A table loaded ahead of its first use
// (ahead) only takes free room, and at most half of the budget, so that it
// never displaces a table that names frames. Called with mu held.
func (s *symbolizer) store(f *symbolFile, table *symbolTable, err error, ahead bool) {
	f.state = symbolsNotLoaded
	f.retryAt = s.tick + symbolRetryBatches
	if err != nil {
		return
	}
	need := table.bytes()
	if ahead && s.used+need > s.budget/2 {
		f.retryAt = 0 // load it on first use, if it can still be opened
		return
	}
	for s.used+need > s.budget {
		var oldest *symbolFile
		for _, other := range s.files {
			if other.state != symbolsLoaded || other.table == nil {
				continue
			}
			if other.used && s.tick-other.lastUse < symbolKeepBatches {
				continue
			}
			if oldest == nil || other.lastUse < oldest.lastUse {
				oldest = other
			}
		}
		if oldest == nil {
			if !s.full {
				s.full = true
				logf("the symbol table budget of %d MiB is full; some native frames stay unnamed (memory.symbols_mib)",
					s.budget>>20)
			}
			return
		}
		s.drop(oldest)
	}
	f.state = symbolsLoaded
	f.table = table
	f.lastUse = s.tick
	f.used = false
	s.used += need
}

// drop frees the table of a loaded file. Called with mu held.
func (s *symbolizer) drop(f *symbolFile) {
	s.used -= f.table.bytes()
	f.table = nil
	f.state = symbolsNotLoaded
	f.retryAt = 0
	s.evicted.Add(1)
}

// stats describes the symbol tables for the debug listener.
func (s *symbolizer) stats() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := map[string]int{
		"budget_bytes": s.budget, "known_files": len(s.files), "evictions": int(s.evicted.Load()),
	}
	for _, f := range s.files {
		if f.state != symbolsLoaded {
			continue
		}
		stats["loaded_files"]++
		stats["loaded_bytes"] += f.table.bytes()
		if f.used {
			stats["used_files"]++
			stats["used_bytes"] += f.table.bytes()
		}
	}
	return stats
}

// open opens the file and checks that it is the one the engine reported.
// It tries the mapping of the process, then the path inside the root
// directory of the process, then the same path on the host.
func (src fileSource) open(want libpf.FileID) (*os.File, error) {
	attempts := []func() (*os.File, error){
		func() (*os.File, error) {
			return openRegular(fmt.Sprintf("/proc/%d/map_files/%x-%x", src.pid, src.start, src.end))
		},
		func() (*os.File, error) {
			root, err := os.OpenRoot(fmt.Sprintf("/proc/%d/root", src.pid))
			if err != nil {
				return nil, err
			}
			defer root.Close()
			return checkRegular(root.OpenFile(strings.TrimLeft(src.path, "/"), os.O_RDONLY|syscall.O_NONBLOCK, 0))
		},
		func() (*os.File, error) { return openRegular(src.path) },
	}
	for _, attempt := range attempts {
		f, err := attempt()
		if err != nil {
			continue
		}
		if id, err := libpf.FileIDFromExecutableReader(f); err == nil && id == want {
			return f, nil
		}
		_ = f.Close()
	}
	return nil, errors.New("the file is not reachable any more")
}

func openRegular(path string) (*os.File, error) {
	return checkRegular(os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0))
}

func checkRegular(f *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("not a regular file")
	}
	return f, nil
}
