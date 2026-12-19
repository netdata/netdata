// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import "errors"

type Config struct {
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	LeasesPath         string `yaml:"leases_path"                   json:"leases_path"`
	ConfPath           string `yaml:"conf_path,omitempty"           json:"conf_path"`
	ConfDir            string `yaml:"conf_dir,omitempty"            json:"conf_dir"`
}

func (c *Collector) validateConfig() error {
	if c.LeasesPath == "" {
		return errors.New("leases_path is not set")
	}
	return nil
}
