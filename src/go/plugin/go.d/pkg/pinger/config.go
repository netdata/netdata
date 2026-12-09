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
	// DefaultPayloadSize is the timestamp and tracking UUID pro-bing writes into every echo.
	// It is also the smallest payload pro-bing accepts.
	DefaultPayloadSize = 24
	// maxPayloadSize is the largest IPv4 datagram minus the minimum IPv4 and ICMP headers.
	maxPayloadSize = 65535 - 20 - 8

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

// EchoConfig sets the echo payload size and the fragmentation policy of outgoing probes.
type EchoConfig struct {
	PayloadSize   int  `yaml:"payload_size,omitempty" json:"payload_size"`
	DoNotFragment bool `yaml:"do_not_fragment,omitempty" json:"do_not_fragment"`
}

type AnalysisConfig struct {
	JitterEWMASamples int `yaml:"jitter_ewma_samples,omitempty" json:"jitter_ewma_samples"`
	JitterSMAWindow   int `yaml:"jitter_sma_window,omitempty" json:"jitter_sma_window"`
}

type Config struct {
	Probe ProbeConfig
	// Echo is for callers that report Sample.LocalMTUErrors: a write the local kernel
	// rejects as too large is then counted in the sample instead of failing the probe.
	// When nil, probes keep pro-bing's default payload and fragmentation policy, and a
	// rejected write fails the probe.
	Echo     *EchoConfig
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

	if cfg.Echo != nil {
		echo := *cfg.Echo
		if echo.PayloadSize < DefaultPayloadSize || echo.PayloadSize > maxPayloadSize {
			return Config{}, fmt.Errorf("payload_size must be between %d and %d bytes", DefaultPayloadSize, maxPayloadSize)
		}
		if echo.DoNotFragment && runtime.GOOS != "linux" {
			return Config{}, errors.New("do_not_fragment is supported only on Linux")
		}
		cfg.Echo = &echo
	}

	if cfg.Analysis.JitterEWMASamples <= 0 {
		cfg.Analysis.JitterEWMASamples = defaultJitterEWMASamples
	}
	if cfg.Analysis.JitterSMAWindow <= 0 {
		cfg.Analysis.JitterSMAWindow = defaultJitterSMAWindow
	}

	return cfg, nil
}
