// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	custom.Log.Level = "warn"
	custom.Memory.LimitMiB = 512
	custom.Memory.SymbolsMiB = 64
	custom.Debug.PprofAddress = "127.0.0.1:6060"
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
			"endpoint: 127.0.0.1:9999\ncpu:\n  samples_per_second: 50\noff_cpu:\n  enabled: yes\n  threshold: 0.1\n" +
				"log:\n  level: warn\nmemory:\n  limit_mib: 512\n  symbols_mib: 64\ndebug:\n  pprof_address: 127.0.0.1:6060\n",
			custom, false,
		},
		"frequency out of range":   {"cpu:\n  samples_per_second: 0\n", pluginConfig{}, true},
		"threshold out of range":   {"off_cpu:\n  threshold: 2\n", pluginConfig{}, true},
		"empty endpoint":           {"endpoint: \"\"\n", pluginConfig{}, true},
		"unknown log level":        {"log:\n  level: verbose\n", pluginConfig{}, true},
		"memory limit too small":   {"memory:\n  limit_mib: 8\n", pluginConfig{}, true},
		"no symbol memory":         {"memory:\n  symbols_mib: 0\n", pluginConfig{}, true},
		"debug listener not local": {"debug:\n  pprof_address: 192.0.2.1:6060\n", pluginConfig{}, true},
		"not yaml":                 {"cpu: [\n", pluginConfig{}, true},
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

func TestCheckLoopback(t *testing.T) {
	tests := map[string]struct {
		address string
		wantErr bool
	}{
		"IPv4 loopback":   {"127.0.0.1:6060", false},
		"IPv6 loopback":   {"[::1]:6060", false},
		"every interface": {"0.0.0.0:6060", true},
		"no host":         {":6060", true},
		"another address": {"192.0.2.1:6060", true},
		"a host name":     {"localhost:6060", true},
		"no port":         {"127.0.0.1", true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.wantErr, checkLoopback(tc.address) != nil)
		})
	}
}
