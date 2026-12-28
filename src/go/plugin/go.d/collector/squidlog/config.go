// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import "github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"

type Config struct {
	UpdateEvery        int    `yaml:"update_every,omitempty" json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Path               string `yaml:"path" json:"path"`
	ExcludePath        string `yaml:"exclude_path,omitempty" json:"exclude_path"`
	logs.ParserConfig  `yaml:",inline" json:""`
}
