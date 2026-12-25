// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import "errors"

type Config struct {
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	SensorsPath        string `yaml:"sensors_path"                  json:"sensors_path"`
}

func (c *Collector) validateConfig() error {
	if c.SensorsPath == "" {
		return errors.New("sensors_path is not set")
	}
	return nil
}
