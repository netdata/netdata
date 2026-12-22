// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

type Config struct {
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Device             string `yaml:"device,omitempty"              json:"device"`
}
