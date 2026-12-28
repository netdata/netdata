// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

type Config struct {
	UpdateEvery        int                `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	LogPath            string             `yaml:"log_path"                      json:"log_path"`
	PerUserStats       matcher.SimpleExpr `yaml:"per_user_stats,omitempty"      json:"per_user_stats"`
}

func (c *Collector) validateConfig() error {
	if c.LogPath == "" {
		return errors.New("log_path is not set")
	}
	return nil
}
