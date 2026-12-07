// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

type HistoryConfig struct {
	Unsupported map[string]any `yaml:",inline" json:"-"`
	Enabled     bool           `yaml:"enabled" json:"enabled"`
	Retention   struct {
		Unsupported map[string]any `yaml:",inline" json:"-"`
		MaxSize     *string        `yaml:"max_size,omitempty" json:"max_size,omitempty"`
		MaxDuration *string        `yaml:"max_duration,omitempty" json:"max_duration,omitempty"`
	} `yaml:"retention,omitempty" json:"retention,omitempty"`
}

func (cfg HistoryConfig) policy() (eventjournal.Policy, error) {
	for key := range cfg.Unsupported {
		return eventjournal.Policy{}, fmt.Errorf("unknown option %q", key)
	}
	for key := range cfg.Retention.Unsupported {
		return eventjournal.Policy{}, fmt.Errorf("unknown retention option %q", key)
	}
	duration := cfg.Retention.MaxDuration
	if duration == nil || strings.TrimSpace(*duration) == "" || *duration == "null" {
		value := dnshistory.DefaultMaxDuration.String()
		duration = &value
	}
	p, err := (eventjournal.RetentionConfig{MaxSize: cfg.Retention.MaxSize, MaxDuration: duration}).Policy(dnshistory.DefaultMaxSize)
	if err != nil {
		return p, err
	}
	// The SDK preallocates an 8 MiB active journal.
	if p.MaxSize < 8<<20 {
		return p, errors.New("retention.max_size must be at least 8MB")
	}
	if p.MaxDuration == 0 {
		return p, errors.New("retention.max_duration must be positive")
	}
	p.RotationSize = min(p.RotationSize, p.MaxSize)
	p.RotationDuration = min(dnshistory.DefaultRotationDuration, p.MaxDuration)
	return p, nil
}
