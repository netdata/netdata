// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import "github.com/netdata/netdata/go/plugins/pkg/confopt"

type Config struct {
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	InstanceName       string           `yaml:"instance_name,omitempty"       json:"instance_name,omitempty"`
	DockerContainer    string           `yaml:"docker_container,omitempty"    json:"docker_container,omitempty"`
}
