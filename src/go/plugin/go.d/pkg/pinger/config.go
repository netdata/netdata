// SPDX-License-Identifier: GPL-3.0-or-later

package pinger

import (
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const (
	defaultJitterEWMASamples = 16
	defaultJitterSMAWindow   = 10
)

type ProbeConfig struct {
	Network    string           `yaml:"network,omitempty" json:"network"`
	Interface  string           `yaml:"interface,omitempty" json:"interface"`
	Privileged bool             `yaml:"privileged" json:"privileged"`
	Packets    int              `yaml:"packets,omitempty" json:"packets"`
	Interval   confopt.Duration `yaml:"interval,omitempty" json:"interval"`
	// Timeout bounds the whole probe, host name resolution included.
	Timeout time.Duration `yaml:"-,omitempty" json:",omitempty"`
}

// EchoConfig configures echo payloads for callers that report local MTU rejections.
type EchoConfig struct {
	PayloadSize   int  `yaml:"payload_size,omitempty" json:"payload_size"`
	DoNotFragment bool `yaml:"do_not_fragment,omitempty" json:"do_not_fragment"`
}

// DefaultPayloadSize is the timestamp and UUID that pro-bing includes in every echo.
const DefaultPayloadSize = 24

type AnalysisConfig struct {
	JitterEWMASamples int `yaml:"jitter_ewma_samples,omitempty" json:"jitter_ewma_samples"`
	JitterSMAWindow   int `yaml:"jitter_sma_window,omitempty" json:"jitter_sma_window"`
}

type Config struct {
	Echo     *EchoConfig
	Probe    ProbeConfig
	Analysis AnalysisConfig
}

func normalizeConfig(cfg Config) (Config, error) {
	if cfg.Probe.Packets <= 0 {
		return Config{}, errors.New("probe packets must be > 0")
	}
	if cfg.Probe.Interval.Duration() <= 0 {
		return Config{}, errors.New("probe interval must be > 0")
	}
	if cfg.Probe.Timeout <= 0 {
		return Config{}, errors.New("probe timeout must be > 0")
	}

	if echo := cfg.Echo; echo != nil {
		// 65535 minus the minimum IPv4 and ICMP headers.
		if echo.PayloadSize < DefaultPayloadSize || echo.PayloadSize > 65507 {
			return Config{}, fmt.Errorf("payload_size must be between %d and 65507 bytes", DefaultPayloadSize)
		}
		if echo.DoNotFragment && runtime.GOOS != "linux" {
			return Config{}, errors.New("do_not_fragment is supported only on Linux")
		}
	}

	if cfg.Analysis.JitterEWMASamples <= 0 {
		cfg.Analysis.JitterEWMASamples = defaultJitterEWMASamples
	}
	if cfg.Analysis.JitterSMAWindow <= 0 {
		cfg.Analysis.JitterSMAWindow = defaultJitterSMAWindow
	}

	return cfg, nil
}
