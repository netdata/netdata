// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// pollResult holds the responses of one poll. The list of an endpoint that failed or was not read is nil.
type pollResult struct {
	overview apiOverview
	nodes    []apiNode
	vhosts   []apiVhost
	queues   []apiQueue
}

// clusterMeta holds the cluster labels that every chart carries.
type clusterMeta struct {
	labels   []metrix.Label  // cluster_id and cluster_name
	labelSet metrix.LabelSet // the same labels, for the cluster-wide charts
}

// poll reads the enabled endpoints in order and stops at the first failure. Without the cluster metadata or the
// overview it returns no result. A later failure returns the responses read before it, together with the error.
func (c *Collector) poll(ctx context.Context) (*pollResult, error) {
	if c.cluster == nil {
		cluster, err := c.fetchClusterMeta(ctx)
		if err != nil {
			return nil, err
		}
		c.cluster = cluster
	}

	var res pollResult
	var err error
	if res.overview, err = fetchJSON[apiOverview](ctx, c, urlPathOverview); err != nil {
		return nil, err
	}
	if res.nodes, err = fetchJSON[[]apiNode](ctx, c, urlPathNodes); err != nil {
		return &res, err
	}
	if res.vhosts, err = fetchJSON[[]apiVhost](ctx, c, urlPathVhosts); err != nil {
		return &res, err
	}
	if c.CollectQueues {
		if res.queues, err = fetchJSON[[]apiQueue](ctx, c, urlPathQueues); err != nil {
			return &res, err
		}
	}
	return &res, ctx.Err()
}

// fetchClusterMeta reads the cluster ID and name. Only a user with the administrator tag can read the definitions
// that hold them; for other users both labels stay empty.
func (c *Collector) fetchClusterMeta(ctx context.Context) (*clusterMeta, error) {
	user, err := fetchJSON[apiWhoami](ctx, c, urlPathWhoami)
	if err != nil {
		return nil, err
	}
	if user.Name == "" {
		return nil, errors.New("not the RabbitMQ management API: '/api/whoami' returned no user name")
	}

	var id, name string
	if isAdministrator(user.Tags) {
		defs, err := fetchJSON[apiDefinitions](ctx, c, urlPathDefinitions)
		if err != nil {
			return nil, err
		}
		id, name = clusterIdentity(defs)
	} else {
		c.Warningf("user '%s' has no 'administrator' tag: the cluster_id and cluster_name labels stay empty", user.Name)
	}

	labels := []metrix.Label{
		{Key: "cluster_id", Value: id},
		{Key: "cluster_name", Value: name},
	}
	return &clusterMeta{
		labels:   labels,
		labelSet: c.metrics.meter.LabelSet(labels...),
	}, nil
}

// isAdministrator reports whether the tags include administrator. Tags of RabbitMQ before 3.8.3 arrive as one
// comma-separated string, hence the substring match.
func isAdministrator(tags []string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool { return strings.Contains(tag, "administrator") })
}

// clusterIdentity returns the cluster ID and name from the global parameters: "unknown" and "unset" when absent.
func clusterIdentity(defs apiDefinitions) (id, name string) {
	id, name = "unknown", "unset"
	for _, param := range defs.GlobalParams {
		switch param.Name {
		case "cluster_name":
			name, _ = param.Value.(string)
		case "internal_cluster_id":
			id, _ = param.Value.(string)
			id = strings.TrimPrefix(id, "rabbitmq-cluster-id-")
		}
	}
	return id, name
}
