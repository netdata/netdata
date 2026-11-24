// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"debug/elf"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSymbolTableLookup(t *testing.T) {
	fn := byte(elf.STT_FUNC)
	table := newSymbolTable([]elf.Symbol{
		{Name: "second", Info: fn, Value: 0x2000, Size: 0x10},
		{Name: "first", Info: fn, Value: 0x1000, Size: 0x100},
		{Name: "unsized", Info: fn, Value: 0x3000},
		{Name: "a_variable", Info: byte(elf.STT_OBJECT), Value: 0x4000, Size: 8},
		{Name: "undefined", Info: fn, Value: 0},
	})

	type result struct {
		name string
		ok   bool
	}
	tests := map[string]struct {
		addr uint64
		want result
	}{
		"before the first symbol":       {0x0fff, result{"", false}},
		"start of a function":           {0x1000, result{"first", true}},
		"inside a function":             {0x10ff, result{"first", true}},
		"gap after a sized function":    {0x1100, result{"", false}},
		"sized function":                {0x2008, result{"second", true}},
		"unsized function runs to next": {0x3fff, result{"unsized", true}},
		"data symbols are ignored":      {0x4004, result{"unsized", true}},
		"far past the last symbol":      {0xffff_ffff, result{"unsized", true}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			n, ok := table.lookup(tc.addr)
			assert.Equal(t, tc.want, result{n, ok})
		})
	}
}

func TestReadSymbolsFromSystemLibc(t *testing.T) {
	// Distribution libraries are stripped, so this exercises the .dynsym fallback.
	// (The test binary itself has no symbol table: "go test" links it with -s.)
	var f *os.File
	for _, path := range []string{
		"/lib/x86_64-linux-gnu/libc.so.6", "/lib/aarch64-linux-gnu/libc.so.6",
		"/lib64/libc.so.6", "/usr/lib64/libc.so.6", "/lib/libc.so.6",
	} {
		if file, err := os.Open(path); err == nil {
			f = file
			break
		}
	}
	if f == nil {
		t.Skip("no glibc found")
	}
	defer f.Close()

	var found bool
	for _, sym := range readSymbols(f) {
		if sym.name == "malloc" {
			found = true
		}
	}
	assert.True(t, found)
}
