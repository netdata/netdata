// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const configFile = "ebpf-profiler.conf"

const (
	// Measured on a 16-CPU host with about 1,000 executables mapped: the
	// live Go heap is about 60 MiB (engine 30, symbol tables 20, the rest
	// buffers), and without a limit the heap grows to 270 MiB while the
	// engine reads the unwind information of every executable at start.
	defaultMemoryLimitMiB = 192
	minMemoryLimitMiB     = 64
	// The tables of the 118 executables that had samples took 18 MiB.
	defaultSymbolsMiB = 32
	maxSymbolsMiB     = 4096
)

// pluginConfig is ebpf-profiler.conf. A missing file means the defaults.
type pluginConfig struct {
	// Enabled turns continuous profiling on or off.
	Enabled bool `yaml:"enabled"`
	// Endpoint is the OTLP/gRPC address of the local otel.plugin.
	Endpoint string `yaml:"endpoint"`
	CPU      struct {
		// SamplesPerSecond is the on-CPU sampling frequency per CPU.
		SamplesPerSecond int `yaml:"samples_per_second"`
	} `yaml:"cpu"`
	OffCPU struct {
		// Enabled adds off-CPU profiling, which hooks every context switch.
		Enabled bool `yaml:"enabled"`
		// Threshold is the fraction of context switches whose stack is captured.
		Threshold float64 `yaml:"threshold"`
	} `yaml:"off_cpu"`
	Log struct {
		// Level is the lowest level of the engine's messages that are logged:
		// debug, info, warn, error or none.
		Level string `yaml:"level"`
	} `yaml:"log"`
	Memory struct {
		// LimitMiB is the soft limit of the Go runtime for the memory of the
		// plugin (GOMEMLIMIT). 0 means no limit.
		LimitMiB int `yaml:"limit_mib"`
		// SymbolsMiB is the memory the symbol tables may hold.
		SymbolsMiB int `yaml:"symbols_mib"`
	} `yaml:"memory"`
	Debug struct {
		// PprofAddress is a loopback IP:port that serves the Go runtime
		// profiles and the plugin counters. Empty means no listener.
		PprofAddress string `yaml:"pprof_address"`
	} `yaml:"debug"`
}

func defaultConfig() pluginConfig {
	var c pluginConfig
	c.Enabled = true
	c.Endpoint = "127.0.0.1:4317"
	c.CPU.SamplesPerSecond = 20
	c.OffCPU.Threshold = 0.01
	c.Log.Level = "error"
	c.Memory.LimitMiB = defaultMemoryLimitMiB
	c.Memory.SymbolsMiB = defaultSymbolsMiB
	return c
}

// configPaths lists where the file can be, the user's directory first.
func configPaths() []string {
	var paths []string
	for _, env := range []string{"NETDATA_USER_CONFIG_DIR", "NETDATA_STOCK_CONFIG_DIR"} {
		if dir := os.Getenv(env); dir != "" {
			paths = append(paths, filepath.Join(dir, configFile))
		}
	}
	return paths
}

// loadConfig reads the first file of paths that exists over the defaults.
func loadConfig(paths []string) (pluginConfig, error) {
	cfg := defaultConfig()
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return cfg, fmt.Errorf("reading %s: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing %s: %w", path, err)
		}
		if err := cfg.validate(); err != nil {
			return cfg, fmt.Errorf("%s: %w", path, err)
		}
		break
	}
	return cfg, nil
}

func (c pluginConfig) validate() error {
	if c.Endpoint == "" {
		return errors.New("endpoint is empty")
	}
	if c.CPU.SamplesPerSecond < 1 || c.CPU.SamplesPerSecond > 1000 {
		return fmt.Errorf("cpu.samples_per_second %d is outside 1..1000", c.CPU.SamplesPerSecond)
	}
	if c.OffCPU.Threshold <= 0 || c.OffCPU.Threshold > 1 {
		return fmt.Errorf("off_cpu.threshold %v is outside ]0, 1]", c.OffCPU.Threshold)
	}
	if _, ok := engineLogLevels[c.Log.Level]; !ok {
		return fmt.Errorf("log.level %q is not one of debug, info, warn, error, none", c.Log.Level)
	}
	if c.Memory.LimitMiB != 0 && c.Memory.LimitMiB < minMemoryLimitMiB {
		return fmt.Errorf("memory.limit_mib %d is below %d (0 means no limit)", c.Memory.LimitMiB, minMemoryLimitMiB)
	}
	if c.Memory.SymbolsMiB < 1 || c.Memory.SymbolsMiB > maxSymbolsMiB {
		return fmt.Errorf("memory.symbols_mib %d is outside 1..%d", c.Memory.SymbolsMiB, maxSymbolsMiB)
	}
	if c.Debug.PprofAddress != "" {
		if err := checkLoopback(c.Debug.PprofAddress); err != nil {
			return fmt.Errorf("debug.pprof_address %q: %w", c.Debug.PprofAddress, err)
		}
	}
	return nil
}
