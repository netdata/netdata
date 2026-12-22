// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// pollResult holds the responses of one poll. The list of an endpoint that failed or was not read is nil.
type pollResult struct {
	overview apiOverview
	nodes    []apiNode
	vhosts   []apiVhost
	queues   []apiQueue
}

// clusterMeta holds the cluster labels that every chart carries. The ID is read on the first poll, and the labels are
// built from it and the cluster name of the first overview.
type clusterMeta struct {
	id       string
	labels   []metrix.Label  // cluster_id and cluster_name; nil until the first overview
	labelSet metrix.LabelSet // the same labels, for the cluster-wide charts
}

// poll reads the enabled endpoints in order and stops at the first failure. Without the overview, or on the first
// poll without the cluster ID, it returns no result. A later failure returns the responses read before it, together
// with the error.
func (c *Collector) poll(ctx context.Context) (*pollResult, error) {
	if c.cluster == nil {
		id, err := c.fetchClusterID(ctx)
		if err != nil {
			return nil, err
		}
		c.cluster = &clusterMeta{
			id: id,
		}
	}

	var res pollResult
	var err error
	if res.overview, err = fetchJSON[apiOverview](ctx, c, urlPathOverview); err != nil {
		return nil, err
	}
	if c.cluster.labels == nil {
		c.setClusterLabels(res.overview.ClusterName)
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

// fetchClusterID checks the user and reads the cluster ID. Only a user with the administrator tag can read it; for
// other users the ID is empty. A RabbitMQ without the ID parameter answers 404, and the ID becomes "unknown".
func (c *Collector) fetchClusterID(ctx context.Context) (string, error) {
	user, err := fetchJSON[apiWhoami](ctx, c, urlPathWhoami)
	if err != nil {
		return "", err
	}
	if user.Name == "" {
		return "", errors.New("not the RabbitMQ management API: '/api/whoami' returned no user name")
	}
	if !isAdministrator(user.Tags) {
		c.Warningf("user '%s' has no 'administrator' tag: the cluster_id label stays empty", user.Name)
		return "", nil
	}

	param, err := fetchJSON[apiGlobalParameter](ctx, c, urlPathClusterID)
	switch {
	case web.IsStatusCode(err, http.StatusNotFound):
		return "unknown", nil
	case err != nil:
		return "", err
	default:
		return strings.TrimPrefix(param.Value, "rabbitmq-cluster-id-"), nil
	}
}

// setClusterLabels builds the cluster labels. The name is the one RabbitMQ reports in the overview: the name set with
// "rabbitmqctl set_cluster_name", or else a default built from the answering node's name and host name, which differs
// between nodes.
func (c *Collector) setClusterLabels(name string) {
	c.cluster.labels = []metrix.Label{
		{Key: "cluster_id", Value: c.cluster.id},
		{Key: "cluster_name", Value: name},
	}
	c.cluster.labelSet = c.metrics.meter.LabelSet(c.cluster.labels...)
}

// isAdministrator reports whether the tags include administrator. Tags of RabbitMQ before 3.8.3 arrive as one
// comma-separated string, hence the substring match.
func isAdministrator(tags []string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool { return strings.Contains(tag, "administrator") })
}
