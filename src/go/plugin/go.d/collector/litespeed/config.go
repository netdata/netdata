// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import "errors"

type Config struct {
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	ReportsDir         string `yaml:"reports_dir"                   json:"reports_dir"`
}

func (c *Collector) validateConfig() error {
	if c.ReportsDir == "" {
		return errors.New("reports_dir is not set")
	}
	return nil
}
