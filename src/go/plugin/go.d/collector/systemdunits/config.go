// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	UpdateEvery           int              `yaml:"update_every,omitempty"             json:"update_every"`
	AutoDetectionRetry    int              `yaml:"autodetection_retry,omitempty"      json:"autodetection_retry"`
	Timeout               confopt.Duration `yaml:"timeout,omitempty"                  json:"timeout"`
	Include               []string         `yaml:"include,omitempty"                  json:"include"`
	SkipTransient         bool             `yaml:"skip_transient"                     json:"skip_transient"`
	CollectUnitFiles      bool             `yaml:"collect_unit_files"                 json:"collect_unit_files"`
	IncludeUnitFiles      []string         `yaml:"include_unit_files,omitempty"       json:"include_unit_files"`
	CollectUnitFilesEvery confopt.Duration `yaml:"collect_unit_files_every,omitempty" json:"collect_unit_files_every"`
}

func (c Config) validate() error {
	if len(c.Include) == 0 {
		return errors.New("'include' is not set")
	}
	return nil
}
