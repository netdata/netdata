// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/couchbase/couchbasefunc"
)

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `yaml:",inline" json:""`
	// QueryURL is the Query service of the Top Queries Function; see funcDeps.queryServiceURL for the default.
	QueryURL  string                        `yaml:"query_url,omitempty"           json:"query_url,omitempty"`
	Functions couchbasefunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("URL not set")
	}
	if _, err := web.NewHTTPRequest(ctx, c.RequestConfig); err != nil {
		return err
	}
	return nil
}
