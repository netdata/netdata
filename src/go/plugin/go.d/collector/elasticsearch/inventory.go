// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// inventory holds the label sets of the charts the job has. A node or index list replaces the previous one only when
// it is nonempty: the charts of a failed or empty reply stay, and writeMetrics gives them gaps.
type inventory struct {
	clusterName string
	cluster     metrix.LabelSet

	// seenHealth and seenStats report whether the cluster health and cluster statistics charts exist.
	seenHealth bool
	seenStats  bool

	nodes   map[string]metrix.LabelSet // by node ID
	indices map[string]metrix.LabelSet // by index name
}

func (inv *inventory) setCluster(meter metrix.SnapshotMeter, name string) {
	inv.clusterName = name
	inv.cluster = meter.LabelSet(metrix.Label{
		Key:   "cluster_name",
		Value: name,
	})
}

// updateInventory adds the charts of the poll's replies. The label sets of known nodes and indices are kept.
func (c *Collector) updateInventory(stats *esStats) {
	inv, meter := &c.inventory, c.metrics.meter
	inv.seenHealth = inv.seenHealth || stats.clusterHealth != nil
	inv.seenStats = inv.seenStats || stats.clusterStats != nil

	cluster := metrix.Label{
		Key:   "cluster_name",
		Value: inv.clusterName,
	}
	if len(stats.nodes) > 0 {
		nodes := make(map[string]metrix.LabelSet, len(stats.nodes))
		for id, node := range stats.nodes {
			labels, ok := inv.nodes[id]
			if !ok {
				labels = meter.LabelSet(
					cluster,
					metrix.Label{
						Key:   "node_id",
						Value: id,
					},
					metrix.Label{
						Key:   "node_name",
						Value: node.Name,
					},
					metrix.Label{
						Key:   "host",
						Value: node.Host,
					},
				)
			}
			nodes[id] = labels
		}
		inv.nodes = nodes
	}
	if len(stats.indices) > 0 {
		indices := make(map[string]metrix.LabelSet, len(stats.indices))
		for _, idx := range stats.indices {
			labels, ok := inv.indices[idx.Index]
			if !ok {
				labels = meter.LabelSet(cluster, metrix.Label{
					Key:   "index",
					Value: idx.Index,
				})
			}
			indices[idx.Index] = labels
		}
		inv.indices = indices
	}
}
