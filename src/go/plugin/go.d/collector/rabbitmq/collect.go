// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type clusterMeta struct {
	id, name string
	labels   metrix.LabelSet
}

type snapshot struct {
	overview apiOverviewResp
	nodes    []apiNodeResp
	vhosts   []apiVhostResp
	queues   []apiQueueResp
}

// A failed request ends the poll. Only complete responses before the failure can supply readings.
func (c *Collector) scrape(ctx context.Context) (*snapshot, error) {
	if c.cluster == nil {
		id, name, err := c.getClusterMeta(ctx)
		if err != nil {
			return nil, err
		}
		c.cluster = &clusterMeta{
			id:   id,
			name: name,
		}
		c.cluster.labels = c.labels()
	}

	var s snapshot
	if err := c.request(ctx, urlPathAPIOverview, &s.overview); err != nil {
		return nil, err
	}
	if err := c.request(ctx, urlPathAPINodes, &s.nodes); err != nil {
		s.nodes = nil
		return &s, err
	}
	if err := c.request(ctx, urlPathAPIVhosts, &s.vhosts); err != nil {
		s.vhosts = nil
		return &s, err
	}
	if c.CollectQueues {
		if err := c.request(ctx, urlPathAPIQueues, &s.queues); err != nil {
			s.queues = nil
			return &s, err
		}
	}
	return &s, ctx.Err()
}

func (c *Collector) request(ctx context.Context, path string, dst any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return fmt.Errorf("create %s request: %w", path, err)
	}
	if err := c.webClient().RequestJSON(req, dst); err != nil {
		return fmt.Errorf("query %s: %w", path, err)
	}
	return nil
}

func (c *Collector) getClusterMeta(ctx context.Context) (id string, name string, err error) {
	var user apiWhoamiResp
	if err := c.request(ctx, urlPathAPIWhoami, &user); err != nil {
		return "", "", err
	}
	if user.Name == "" {
		return "", "", fmt.Errorf("unexpected response: whoami: user name is empty")
	}

	// In RabbitMQ < 3.8.3 the `tags` field may be returned as a single string
	// (e.g. "administrator,management") instead of an array. We intentionally
	// treat it as one tag and do not split on commas here.
	if !slices.ContainsFunc(user.Tags, func(s string) bool {
		return strings.Contains(s, "administrator")
	}) {
		c.Warning("user lacks 'administrator' tag: cluster ID and name cannot be collected")
		return "", "", nil
	}

	var resp apiDefinitionsResp
	if err := c.request(ctx, urlPathAPIDefinitions, &resp); err != nil {
		return "", "", err
	}

	id = "unknown"
	name = "unset"

	for _, v := range resp.GlobalParams {
		switch v.Name {
		case "cluster_name":
			name, _ = v.Value.(string)
		case "internal_cluster_id":
			id, _ = v.Value.(string)
			id = strings.TrimPrefix(id, "rabbitmq-cluster-id-")
		}
	}

	return id, name, nil
}

func (c *Collector) webClient() *web.Client {
	return web.DoHTTP(c.httpClient).OnNokCode(func(resp *http.Response) (bool, error) {
		var msg struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&msg); err == nil && msg.Error != "" {
			return false, fmt.Errorf("err '%s', reason '%s'", msg.Error, msg.Reason)
		}
		return false, nil
	})
}
