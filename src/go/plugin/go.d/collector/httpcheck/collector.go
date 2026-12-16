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

	"github.com/netdata/netdata/go/plugins/pkg/credentialfile"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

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
		Config:         defaultConfig(),
		store:          metrix.NewCollectorStore(),
		statCookieFile: credentialfile.Stat,
		openCookieFile: credentialfile.Open,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	httpClient      *http.Client
	responsePattern *regexp.Regexp
	headerRules     []headerRule

	statCookieFile    func(context.Context, string) (time.Time, error)
	openCookieFile    func(context.Context, string) (io.ReadCloser, error)
	cookieFileModTime time.Time

	lastStatus    string
	stateDuration int // seconds in lastStatus
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	responsePattern, err := regexp.Compile(c.ResponseMatch) // an empty pattern matches any body
	if err != nil {
		return fmt.Errorf("parse 'response_match': %w", err)
	}
	c.responsePattern = responsePattern

	headerRules, err := parseHeaderRules(c.HeaderMatch)
	if err != nil {
		return fmt.Errorf("parse 'header_match': %w", err)
	}
	c.headerRules = headerRules

	httpClient, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = httpClient

	c.metrics = newMetrics(c.store, c.URL)

	return nil
}

// Check builds the request and reads the configured files, but sends nothing: an endpoint that
// is down must not stop the job from being created.
func (c *Collector) Check(ctx context.Context) error {
	_, err := c.prepareRequest(ctx)
	return err
}

// Test sends one request when a user tests the configuration. A failed check is a valid result.
func (c *Collector) Test(ctx context.Context) error {
	_, err := c.probe(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}
