// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"debug/elf"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile"
)

func TestCheckKernelRelease(t *testing.T) {
	tests := map[string]struct {
		release string
		wantErr bool
	}{
		"minimum":         {"5.10.0", false},
		"newer minor":     {"5.15.0-91-generic", false},
		"newer major":     {"6.8.0", false},
		"older minor":     {"5.9.16", true},
		"older major":     {"4.19.0", true},
		"not a version":   {"linux", true},
		"empty release":   {"", true},
		"distro suffix":   {"5.14.0-427.el9.x86_64", false},
		"two digit major": {"10.0.0", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := checkKernelRelease(tc.release)
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
		})
	}
}

func TestLoadConfig(t *testing.T) {
	write := func(t *testing.T, content string) string {
		path := filepath.Join(t.TempDir(), configFile)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	custom := defaultConfig()
	custom.Endpoint = "127.0.0.1:9999"
	custom.CPU.SamplesPerSecond = 50
	custom.OffCPU.Enabled = true
	custom.OffCPU.Threshold = 0.1
	disabled := defaultConfig()
	disabled.Enabled = false

	tests := map[string]struct {
		content string // "" means no file
		want    pluginConfig
		wantErr bool
	}{
		"no file gives the defaults":        {"", defaultConfig(), false},
		"partial file keeps other defaults": {"enabled: no\n", disabled, false},
		"every key": {
			"endpoint: 127.0.0.1:9999\ncpu:\n  samples_per_second: 50\noff_cpu:\n  enabled: yes\n  threshold: 0.1\n",
			custom, false,
		},
		"frequency out of range": {"cpu:\n  samples_per_second: 0\n", pluginConfig{}, true},
		"threshold out of range": {"off_cpu:\n  threshold: 2\n", pluginConfig{}, true},
		"empty endpoint":         {"endpoint: \"\"\n", pluginConfig{}, true},
		"not yaml":               {"cpu: [\n", pluginConfig{}, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			paths := []string{filepath.Join(t.TempDir(), "missing.conf")}
			if tc.content != "" {
				paths = append(paths, write(t, tc.content))
			}
			got, err := loadConfig(paths)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestStockConfigIsTheDefaults(t *testing.T) {
	got, err := loadConfig([]string{configFile})
	require.NoError(t, err)
	assert.Equal(t, defaultConfig(), got)
}

// profileBatch builds one sample on a two-location stack in one mapping of
// file "f1": location 1 has no line (address 0x1010), location 2 is already
// named "known" by the engine. The sample carries thread.name, thread.id and
// cpu.logical_number.
func profileBatch() pprofile.Profiles {
	profiles := pprofile.NewProfiles()
	dict := profiles.Dictionary()
	strings := dict.StringTable()
	for _, s := range []string{"", attrFileID, "thread.name", attrThreadID, attrCPUNumber, "known"} {
		strings.Append(s)
	}
	attr := func(key int32, set func(a pprofile.KeyValueAndUnit)) {
		a := dict.AttributeTable().AppendEmpty()
		a.SetKeyStrindex(key)
		set(a)
	}
	dict.AttributeTable().AppendEmpty()
	attr(1, func(a pprofile.KeyValueAndUnit) { a.Value().SetStr("f1") })
	attr(2, func(a pprofile.KeyValueAndUnit) { a.Value().SetStr("worker") })
	attr(3, func(a pprofile.KeyValueAndUnit) { a.Value().SetInt(4242) })
	attr(4, func(a pprofile.KeyValueAndUnit) { a.Value().SetInt(3) })

	dict.MappingTable().AppendEmpty()
	dict.MappingTable().AppendEmpty().AttributeIndices().Append(1)

	dict.FunctionTable().AppendEmpty()
	dict.FunctionTable().AppendEmpty().SetNameStrindex(5)

	dict.LocationTable().AppendEmpty()
	unnamed := dict.LocationTable().AppendEmpty()
	unnamed.SetMappingIndex(1)
	unnamed.SetAddress(0x1010)
	known := dict.LocationTable().AppendEmpty()
	known.SetMappingIndex(1)
	known.SetAddress(0x2000)
	known.Lines().AppendEmpty().SetFunctionIndex(1)

	dict.StackTable().AppendEmpty()
	dict.StackTable().AppendEmpty().LocationIndices().Append(1, 2)

	sample := profiles.ResourceProfiles().AppendEmpty().ScopeProfiles().AppendEmpty().
		Profiles().AppendEmpty().Samples().AppendEmpty()
	sample.SetStackIndex(1)
	sample.AttributeIndices().Append(2, 3, 4)
	return profiles
}

// frameNames lists, per location, the names of its lines' functions.
func frameNames(profiles pprofile.Profiles) [][]string {
	dict := profiles.Dictionary()
	var out [][]string
	for l := 0; l < dict.LocationTable().Len(); l++ {
		names := []string{}
		lines := dict.LocationTable().At(l).Lines()
		for i := 0; i < lines.Len(); i++ {
			fn := dict.FunctionTable().At(int(lines.At(i).FunctionIndex()))
			names = append(names, dict.StringTable().At(int(fn.NameStrindex())))
		}
		out = append(out, names)
	}
	return out
}

func sampleAttributes(profiles pprofile.Profiles) []int32 {
	return profiles.ResourceProfiles().At(0).ScopeProfiles().At(0).
		Profiles().At(0).Samples().At(0).AttributeIndices().AsRaw()
}

func TestRewrite(t *testing.T) {
	fn := byte(elf.STT_FUNC)
	table := newSymbolTable([]elf.Symbol{
		{Name: "_ZN3foo3barEv", Info: fn, Value: 0x1000, Size: 0x100},
	})

	tests := map[string]struct {
		tables     map[string]symbolTable
		wantFrames [][]string
	}{
		"known executable: the unnamed frame gets its demangled function": {
			map[string]symbolTable{"f1": table},
			[][]string{{}, {"foo::bar"}, {"known"}},
		},
		"unknown executable: the frame stays without a line": {
			map[string]symbolTable{"other": table},
			[][]string{{}, {}, {"known"}},
		},
		"address outside every function: the frame stays without a line": {
			map[string]symbolTable{"f1": newSymbolTable([]elf.Symbol{
				{Name: "far", Info: fn, Value: 0x9000, Size: 0x10},
			})},
			[][]string{{}, {}, {"known"}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sym := newSymbolizer(maxSymbols)
			sym.tables = tc.tables
			profiles := profileBatch()

			rewrite(profiles, sym)

			assert.Equal(t, tc.wantFrames, frameNames(profiles))
			// thread.name stays; thread.id and cpu.logical_number are removed.
			assert.Equal(t, []int32{2}, sampleAttributes(profiles))
		})
	}
}

func TestSymbolizerBudget(t *testing.T) {
	fn := byte(elf.STT_FUNC)
	two := newSymbolTable([]elf.Symbol{
		{Name: "a", Info: fn, Value: 0x1000, Size: 0x10},
		{Name: "b", Info: fn, Value: 0x2000, Size: 0x10},
	})
	sym := newSymbolizer(3)

	sym.store("first", two)
	sym.store("second", two)

	_, first := sym.lookup("first", 0x1000)
	_, second := sym.lookup("second", 0x1000)
	assert.Equal(t, []bool{true, false}, []bool{first, second})
	assert.Equal(t, 0, sym.budget)
}
