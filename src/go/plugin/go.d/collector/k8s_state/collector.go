// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"os"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("k8s_state", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			Disabled: true,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	// Every successful cycle reports the whole cluster state, so a missing series belongs to a deleted object.
	store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1))
	return &Collector{
		store:         store,
		metrics:       newCollectorMetrics(store),
		newKubeClient: newKubeClient,
		gkeMetadata: &http.Client{
			Timeout: time.Second,
		},
		nodeName: os.Getenv("MY_NODE_NAME"),
		state:    newClusterState(),
	}
}

type Config struct {
	UpdateEvery        int `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	newKubeClient func() (kubernetes.Interface, error)
	client        kubernetes.Interface
	gkeMetadata   *http.Client

	// nodeName limits nodes and pods to one node. Empty means the whole cluster.
	nodeName string

	cluster clusterIdentity
	state   *clusterState
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	client, err := c.newKubeClient()
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	c.client = client
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	ver, err := discovery.ToServerVersionInterfaceWithContext(c.client.Discovery()).ServerVersionWithContext(ctx)
	if err != nil {
		return fmt.Errorf("connect to the Kubernetes API server: %w", err)
	}
	c.Infof("connected to the Kubernetes API server %s", ver)
	return nil
}

// Run keeps the cluster state up to date until the job stops. Until the state is complete, Collect reports no metrics.
func (c *Collector) Run(ctx context.Context, ready func()) error {
	ready()
	c.cluster = c.identifyCluster(ctx)
	return c.watchCluster(ctx)
}

func (c *Collector) Collect(context.Context) error {
	c.collectClusterState()
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
