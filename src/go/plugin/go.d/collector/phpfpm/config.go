// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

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
	Socket             string `yaml:"socket,omitempty"              json:"socket"`
	Address            string `yaml:"address,omitempty"             json:"address"`
	FcgiPath           string `yaml:"fcgi_path,omitempty"           json:"fcgi_path"`
}

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1/status?full&json",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
		FcgiPath: "/status",
	}
}

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.Socket != "" || c.Address != "" {
		return nil
	}
	if c.URL == "" {
		return errors.New("no 'url', 'address' or 'socket' set")
	}
	// Building a request checks the URL and reads the bearer token file.
	_, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	return err
}
