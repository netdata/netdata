// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"                          json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"                   json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty"            json:"autodetection_retry"`
	Source             string           `yaml:"source"                                   json:"source"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"                        json:"timeout"`
	DaysUntilWarn      int64            `yaml:"days_until_expiration_warning,omitempty"  json:"days_until_expiration_warning"`
	DaysUntilCrit      int64            `yaml:"days_until_expiration_critical,omitempty" json:"days_until_expiration_critical"`
}

func (c *Collector) validateConfig() error {
	if c.Source == "" {
		return errors.New("source is not set")
	}
	if c.Timeout.Duration() <= 0 {
		return errors.New("timeout must be greater than zero")
	}
	return nil
}
