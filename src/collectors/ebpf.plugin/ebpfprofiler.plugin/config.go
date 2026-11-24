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
}

func defaultConfig() pluginConfig {
	var c pluginConfig
	c.Enabled = true
	c.Endpoint = "127.0.0.1:4317"
	c.CPU.SamplesPerSecond = 20
	c.OffCPU.Threshold = 0.01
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
	return nil
}
