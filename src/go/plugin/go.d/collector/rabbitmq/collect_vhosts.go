// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (c *Collector) collectVhosts(vhosts []apiVhostResp, mode pollMode) {
	for i := range vhosts {
		v := &vhosts[i]
		identity := []metrix.Label{{Key: "vhost", Value: v.Name}}
		item := c.track(&c.metrics.vhosts, mode, identity)
		if item == nil {
			continue
		}
		status := getVhostStatus(v)
		fields := v.MessageStats.counters()
		fields["running"] = flag(status == "running")
		fields["stopped"] = flag(status == "stopped")
		fields["partial"] = flag(status == "partial")
		fields["ready"] = float64(v.MessagesReady)
		fields["unacknowledged"] = float64(v.MessagesUnacknowledged)
		c.metrics.vhosts.gauge.ObserveFields(fields, item.labels)
	}
}

func getVhostStatus(vhost *apiVhostResp) string {
	// https://github.com/rabbitmq/rabbitmq-server/blob/c8394095990c2eb9e2f4b142e7816a653c9e5011/deps/rabbitmq_management/priv/www/js/formatters.js#L1058

	var ok, nok int

	for _, v := range vhost.ClusterState {
		switch v {
		case "stopped", "nodedown":
			nok++
		case "running":
			ok++
		}
	}

	switch {
	case nok == 0:
		return "running"
	case ok == 0:
		return "stopped"
	default:
		return "partial"
	}
}
