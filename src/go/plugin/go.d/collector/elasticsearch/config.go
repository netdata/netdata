// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"context"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/elasticsearch/elasticsearchfunc"
)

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
		ClusterMode:          false,
		CollectNodeStats:     true,
		CollectClusterHealth: true,
		CollectClusterStats:  true,
		CollectIndicesStats:  false,
		Functions: elasticsearchfunc.FunctionsConfig{
			TopQueries: elasticsearchfunc.TopQueriesConfig{
				Limit: elasticsearchfunc.DefaultTopQueriesLimit,
			},
		},
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `yaml:",inline" json:""`
	// ClusterMode collects the statistics of every node in the cluster instead of only the local node.
	// Index statistics are not collected in cluster mode.
	ClusterMode          bool                              `yaml:"cluster_mode"                  json:"cluster_mode"`
	CollectNodeStats     bool                              `yaml:"collect_node_stats"            json:"collect_node_stats"`
	CollectClusterHealth bool                              `yaml:"collect_cluster_health"        json:"collect_cluster_health"`
	CollectClusterStats  bool                              `yaml:"collect_cluster_stats"         json:"collect_cluster_stats"`
	CollectIndicesStats  bool                              `yaml:"collect_indices_stats"         json:"collect_indices_stats"`
	Functions            elasticsearchfunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("URL not set")
	}
	if !c.CollectNodeStats && !c.CollectClusterHealth && !c.CollectClusterStats && !c.collectIndicesStats() {
		return errors.New("all API calls are disabled")
	}
	if _, err := web.NewHTTPRequest(ctx, c.RequestConfig); err != nil {
		return err
	}
	return nil
}

// collectIndicesStats reports whether index statistics are collected: never in cluster mode.
func (c *Config) collectIndicesStats() bool {
	return c.CollectIndicesStats && !c.ClusterMode
}
