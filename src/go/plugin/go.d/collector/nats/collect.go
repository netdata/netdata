// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// pollResult holds the responses of one poll. The response of an endpoint that failed or was not read is nil.
type pollResult struct {
	healthy   bool
	varz      *varzResponse
	accounts  *accstatzResponse
	routes    *routezResponse
	gateways  *gatewayzResponse
	leafNodes *leafzResponse
	jetStream *jszResponse
}

// serverScope holds the labels that every chart carries, and the label sets of the charts that always exist.
type serverScope struct {
	labels    []metrix.Label             // cluster_name, server_id and server_name
	labelSet  metrix.LabelSet            // the same labels, for the server and JetStream charts
	endpoints map[string]metrix.LabelSet // by endpoint path, for the HTTP endpoint charts
}

// httpEndpoints are the monitoring API endpoints to chart. /varz leaves out an endpoint until its first request.
var httpEndpoints = []string{
	"/",
	"/varz",
	"/connz",
	"/routez",
	"/gatewayz",
	"/leafz",
	"/subsz",
	"/stacksz",
	"/accountz",
	"/accstatz",
	"/jsz",
	"/healthz",
	"/ipqueuesz",
	"/raftz",
}

// poll reads the endpoints in order and stops at the first failure. Without a health status, or before the first
// /varz response supplies the server labels, it returns no result. A later failure returns the responses read before
// it, together with the error.
func (c *Collector) poll(ctx context.Context) (*pollResult, error) {
	var res pollResult
	var err error
	if res.healthy, err = c.fetchHealthz(ctx); err != nil {
		return nil, err
	}
	if res.varz, err = fetchJSON[varzResponse](ctx, c, urlPathVarz, ""); err != nil {
		if c.server == nil {
			return nil, err
		}
		return &res, err
	}
	c.updateServer(res.varz)

	// Without "unused", NATS leaves out the accounts that have no connections.
	if res.accounts, err = fetchJSON[accstatzResponse](ctx, c, urlPathAccstatz, web.URLQuery("unused", "1")); err != nil {
		return &res, err
	}
	if res.routes, err = fetchJSON[routezResponse](ctx, c, urlPathRoutez, ""); err != nil {
		return &res, err
	}
	if res.gateways, err = fetchJSON[gatewayzResponse](ctx, c, urlPathGatewayz, ""); err != nil {
		return &res, err
	}
	if res.leafNodes, err = fetchJSON[leafzResponse](ctx, c, urlPathLeafz, ""); err != nil {
		return &res, err
	}
	if res.jetStream, err = fetchJSON[jszResponse](ctx, c, urlPathJsz, ""); err != nil {
		return &res, err
	}
	return &res, ctx.Err()
}

// updateServer applies the server labels of a /varz response to all charts when they changed. NATS has a new server ID
// after each restart.
func (c *Collector) updateServer(varz *varzResponse) {
	labels := []metrix.Label{
		{Key: "cluster_name", Value: varz.Cluster.Name},
		{Key: "server_id", Value: varz.ServerID},
		{Key: "server_name", Value: varz.ServerName},
	}
	if c.server != nil && slices.Equal(c.server.labels, labels) {
		return
	}
	c.server = c.newServerScope(labels)
	c.relabelEntities()
}

func (c *Collector) newServerScope(labels []metrix.Label) *serverScope {
	server := &serverScope{
		labels:    labels,
		labelSet:  c.metrics.meter.LabelSet(labels...),
		endpoints: make(map[string]metrix.LabelSet, len(httpEndpoints)),
	}
	for _, path := range httpEndpoints {
		endpoint := []metrix.Label{{Key: "http_endpoint", Value: path}}
		server.endpoints[path] = c.metrics.meter.LabelSet(slices.Concat(endpoint, labels)...)
	}
	return server
}
