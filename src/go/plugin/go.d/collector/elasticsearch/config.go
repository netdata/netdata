// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const defaultTopQueriesLimit = 500

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1:9200",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second * 2),
			},
		},
		ClusterMode: false,

		DoNodeStats:     true,
		DoClusterStats:  true,
		DoClusterHealth: true,
		DoIndicesStats:  false,
		Functions: FunctionsConfig{
			TopQueries: TopQueriesConfig{
				Limit: defaultTopQueriesLimit,
			},
		},
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `                yaml:",inline"                       json:""`
	ClusterMode        bool            `yaml:"cluster_mode"                  json:"cluster_mode"`
	DoNodeStats        bool            `yaml:"collect_node_stats"            json:"collect_node_stats"`
	DoClusterHealth    bool            `yaml:"collect_cluster_health"        json:"collect_cluster_health"`
	DoClusterStats     bool            `yaml:"collect_cluster_stats"         json:"collect_cluster_stats"`
	DoIndicesStats     bool            `yaml:"collect_indices_stats"         json:"collect_indices_stats"`
	Functions          FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c Config) topQueriesTimeout() time.Duration {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.Timeout.Duration()
	}
	return c.Functions.TopQueries.Timeout.Duration()
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return defaultTopQueriesLimit
	}
	return c.Functions.TopQueries.Limit
}
