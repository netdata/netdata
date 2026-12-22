// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"context"
	"errors"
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
				URL: "http://127.0.0.1:2812",
				// The credentials of the control file that Monit ships.
				Username: "admin",
				Password: "monit",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
	}
}

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	// Building a request checks the URL and reads the bearer token file.
	_, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	return err
}
