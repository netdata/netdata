// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/credentialfile"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("httpcheck", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 5,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			AcceptedStatuses: []int{200},
		},

		store:            metrix.NewCollectorStore(),
		acceptedStatuses: make(map[int]bool),
		statCookieFile:   credentialfile.Stat,
		openCookieFile:   credentialfile.Open,
	}
}

type (
	Config struct {
		Vnode            string `yaml:"vnode,omitempty"          json:"vnode"`
		UpdateEvery      int    `yaml:"update_every,omitempty"   json:"update_every"`
		web.HTTPConfig   `                    yaml:",inline"                  json:""`
		AcceptedStatuses []int               `yaml:"status_accepted"          json:"status_accepted"`
		ResponseMatch    string              `yaml:"response_match,omitempty" json:"response_match"`
		CookieFile       string              `yaml:"cookie_file,omitempty"    json:"cookie_file"`
		HeaderMatch      []headerMatchConfig `yaml:"header_match,omitempty"   json:"header_match"`
	}
	headerMatchConfig struct {
		Exclude bool   `yaml:"exclude" json:"exclude"`
		Key     string `yaml:"key"     json:"key"`
		Value   string `yaml:"value"   json:"value"`
	}
)

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	httpClient *http.Client

	acceptedStatuses  map[int]bool
	reResponse        *regexp.Regexp
	headerMatch       []headerMatch
	cookieFileModTime time.Time
	statCookieFile    func(context.Context, string) (time.Time, error)
	openCookieFile    func(context.Context, string) (io.ReadCloser, error)

	store      metrix.CollectorStore
	metrics    collectorMetrics
	lastStatus string
	inState    int
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	httpClient, err := c.initHTTPClient(ctx)
	if err != nil {
		return fmt.Errorf("init HTTP client: %v", err)
	}
	c.httpClient = httpClient

	re, err := c.initResponseMatchRegexp()
	if err != nil {
		return fmt.Errorf("init response match regexp: %v", err)
	}
	c.reResponse = re

	hm, err := c.initHeaderMatch()
	if err != nil {
		return fmt.Errorf("init header match: %v", err)
	}
	c.headerMatch = hm

	for _, v := range c.AcceptedStatuses {
		c.acceptedStatuses[v] = true
	}

	c.metrics = newCollectorMetrics(c.store, c.URL)

	c.Debugf("using HTTP timeout %s", c.Timeout.Duration())
	c.Debugf("using accepted HTTPConfig statuses %v", c.AcceptedStatuses)
	if c.reResponse != nil {
		c.Debugf("using response match regexp %s", c.reResponse)
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.prepareRequest(ctx)
	return err
}

func (c *Collector) Test(ctx context.Context) error {
	// DynCfg runs a probe outside the scheduled metric cycle.
	_, err := c.probe(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) Collect(ctx context.Context) error {
	result, err := c.probe(ctx)
	if err != nil {
		return err
	}

	if result.status != c.lastStatus {
		c.lastStatus = result.status
		c.inState = 0
	}
	c.inState += c.UpdateEvery

	c.metrics.status.Enable(result.status)
	c.metrics.inState.Observe(float64(c.inState))
	c.metrics.responseTime.Observe(float64(result.responseTime))
	c.metrics.responseLength.Observe(float64(result.responseLength))
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
