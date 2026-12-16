// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"errors"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type (
	Config struct {
		Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
		UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
		AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
		web.HTTPConfig     `                    yaml:",inline"                       json:""`
		AcceptedStatuses   []int               `yaml:"status_accepted"               json:"status_accepted"`
		ResponseMatch      string              `yaml:"response_match,omitempty"      json:"response_match"`
		CookieFile         string              `yaml:"cookie_file,omitempty"         json:"cookie_file"`
		HeaderMatch        []headerMatchConfig `yaml:"header_match,omitempty"        json:"header_match"`
	}
	headerMatchConfig struct {
		Exclude bool   `yaml:"exclude" json:"exclude"`
		Key     string `yaml:"key"     json:"key"`
		Value   string `yaml:"value"   json:"value"`
	}
)

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				Method: http.MethodGet,
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
		AcceptedStatuses: []int{http.StatusOK},
	}
}

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	return nil
}
