// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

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
	Node               string `yaml:"node,omitempty"                json:"node"`
	Databases          string `yaml:"databases,omitempty"           json:"databases"`
}

// localNode names the node that answers a request.
const localNode = "_local"

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1:5984",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(2 * time.Second),
			},
		},
		Node: localNode,
	}
}

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	if c.Node == "" {
		return errors.New("'node' not set")
	}
	// Building a request checks the URL and reads the bearer token file.
	_, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	return err
}
