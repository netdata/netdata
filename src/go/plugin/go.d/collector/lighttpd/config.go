// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"errors"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `       yaml:",inline"                       json:""`
}

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1/server-status?auto",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(2 * time.Second),
			},
		},
	}
}

func (c Config) validateConfig() error {
	if c.URL == "" {
		return errors.New("URL is required but not set")
	}
	if !strings.HasSuffix(c.URL, "?auto") {
		return errors.New("Lighttpd status URL must end in '?auto'")
	}
	return nil
}
