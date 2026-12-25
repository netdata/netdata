// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	ConfPath           string           `yaml:"conf_path,omitempty"           json:"conf_path"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Cumulative         bool             `yaml:"cumulative_stats"              json:"cumulative_stats"`
	UseTLS             bool             `yaml:"use_tls,omitempty"             json:"use_tls"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
}

func defaultConfig() Config {
	return Config{
		Address:  "127.0.0.1:8953",
		ConfPath: "/etc/unbound/unbound.conf",
		Timeout:  confopt.Duration(time.Second),
		UseTLS:   true,
		TLSConfig: tlscfg.TLSConfig{
			TLSCert: "/etc/unbound/unbound_control.pem",
			TLSKey:  "/etc/unbound/unbound_control.key",
			// unbound-control-setup creates a self-signed server certificate for the name "unbound".
			InsecureSkipVerify: true,
		},
	}
}
