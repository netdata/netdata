// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	OpticalInterfaces  string           `yaml:"optical_interfaces,omitempty"  json:"optical_interfaces"`
}

// interfaceNames returns the names listed in optical_interfaces in their configured order. A repeated name is the
// same interface and is returned once.
func (c Config) interfaceNames() []string {
	var names []string
	for name := range strings.FieldsSeq(c.OpticalInterfaces) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}
