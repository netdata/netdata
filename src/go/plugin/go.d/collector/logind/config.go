// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

func defaultConfig() Config {
	return Config{
		Timeout: confopt.Duration(time.Second),
	}
}
