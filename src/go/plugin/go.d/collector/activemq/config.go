// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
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
	Webadmin           string `yaml:"webadmin,omitempty"            json:"webadmin"`
	MaxQueues          int    `yaml:"max_queues"                    json:"max_queues"`
	MaxTopics          int    `yaml:"max_topics"                    json:"max_topics"`
	QueuesFilter       string `yaml:"queues_filter,omitempty"       json:"queues_filter"`
	TopicsFilter       string `yaml:"topics_filter,omitempty"       json:"topics_filter"`
}

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1:8161",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
		Webadmin:  "admin",
		MaxQueues: 50,
		MaxTopics: 50,
	}
}

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	if _, err := web.ParseURL(c.URL); err != nil {
		return err
	}
	if c.Webadmin == "" {
		return errors.New("'webadmin' not set")
	}
	if c.MaxQueues < 0 {
		return errors.New("'max_queues' must not be negative")
	}
	if c.MaxTopics < 0 {
		return errors.New("'max_topics' must not be negative")
	}
	return nil
}
