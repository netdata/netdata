// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type pollMode int

const (
	probe    pollMode = iota // discover labels without recording samples
	complete                 // replace membership
	partial                  // keep the last complete membership
)

type inventory struct {
	serverID          string
	serverLabels      []metrix.Label
	server            metrix.LabelSet
	endpoints         map[string]metrix.LabelSet
	accounts          members[string]
	routes            members[uint64]
	inbound, outbound members[gatewayKey]
	leaves            members[leafKey]
}

type gatewayKey struct {
	remote string
	cid    uint64
}

type leafKey struct {
	name, account, ip string
	port              int
}

type members[K comparable] map[K]*member

type member struct {
	labels metrix.LabelSet
	seen   bool
}

func newInventory() inventory {
	return inventory{
		endpoints: make(map[string]metrix.LabelSet),
		accounts:  make(members[string]),
		routes:    make(members[uint64]),
		inbound:   make(members[gatewayKey]),
		outbound:  make(members[gatewayKey]),
		leaves:    make(members[leafKey]),
	}
}

func (c *Collector) setServerLabels(meta serverMeta) {
	inv := &c.inventory
	inv.serverID = meta.ID
	inv.serverLabels = []metrix.Label{
		{Key: "cluster_name", Value: meta.Cluster.Name},
		{Key: "server_id", Value: meta.ID},
		{Key: "server_name", Value: meta.Name},
	}
	inv.server = c.metrics.meter.LabelSet(inv.serverLabels...)
	for _, path := range httpEndpoints {
		labels := append(inv.serverLabels, metrix.Label{
			Key:   "http_endpoint",
			Value: path,
		})
		inv.endpoints[path] = c.metrics.meter.LabelSet(labels...)
	}
}

// track returns a member only if this poll may publish its readings.
func (m members[K]) track(c *Collector, mode pollMode, key K, labels ...metrix.Label) *member {
	e := m[key]
	if e == nil {
		if mode == partial {
			return nil
		}
		e = &member{
			labels: c.metrics.meter.LabelSet(append(labels, c.inventory.serverLabels...)...),
		}
		m[key] = e
	}
	e.seen = true
	if mode == probe {
		return nil
	}
	return e
}

func (m members[K]) finish(mode pollMode, r readings) {
	for key, e := range m {
		switch {
		case e.seen:
			e.seen = false
		case mode == partial:
			r.observeGap(e.labels)
		default:
			delete(m, key)
		}
	}
}

func (c *Collector) updateEntities(res *pollResult, mode pollMode) {
	inv := &c.inventory
	for _, a := range res.accounts {
		if e := inv.accounts.track(c, mode, a.Account, metrix.Label{
			Key:   "account",
			Value: a.Account,
		}); e != nil {
			c.metrics.account.ObserveFields(accountFields(a), e.labels)
		}
	}
	inv.accounts.finish(mode, c.metrics.account)

	for _, r := range res.routes {
		if e := inv.routes.track(c, mode, r.Rid,
			metrix.Label{
				Key:   "route_id",
				Value: strconv.FormatUint(r.Rid, 10),
			},
			metrix.Label{
				Key:   "remote_id",
				Value: r.RemoteID,
			}); e != nil {
			c.metrics.route.ObserveFields(routeFields(r), e.labels)
		}
	}
	inv.routes.finish(mode, c.metrics.route)

	for remote, gw := range res.gateways.OutboundGateways {
		c.updateGateway(mode, inv.outbound, c.metrics.outbound, res.gateways.Name, remote, gw)
	}
	inv.outbound.finish(mode, c.metrics.outbound)
	for remote, gateways := range res.gateways.InboundGateways {
		for _, gw := range gateways {
			c.updateGateway(mode, inv.inbound, c.metrics.inbound, res.gateways.Name, remote, gw)
		}
	}
	inv.inbound.finish(mode, c.metrics.inbound)

	for _, l := range res.leaves {
		key := leafKey{
			name:    l.Name,
			account: l.Account,
			ip:      l.IP,
			port:    l.Port,
		}
		if e := inv.leaves.track(c, mode, key,
			metrix.Label{
				Key:   "remote_name",
				Value: l.Name,
			},
			metrix.Label{
				Key:   "account",
				Value: l.Account,
			},
			metrix.Label{
				Key:   "ip",
				Value: l.IP,
			},
			metrix.Label{
				Key:   "port",
				Value: strconv.Itoa(l.Port),
			}); e != nil {
			c.metrics.leaf.ObserveFields(leafFields(l), e.labels)
		}
	}
	inv.leaves.finish(mode, c.metrics.leaf)
}

func (c *Collector) updateGateway(
	mode pollMode,
	group members[gatewayKey],
	r readings,
	local, remote string,
	gw *remoteGatewayInfo,
) {
	if gw == nil {
		return
	}
	conn := gw.Connection
	key := gatewayKey{
		remote: remote,
		cid:    conn.Cid,
	}
	if e := group.track(c, mode, key,
		metrix.Label{
			Key:   "gateway",
			Value: local,
		},
		metrix.Label{
			Key:   "remote_gateway",
			Value: remote,
		},
		metrix.Label{
			Key:   "cid",
			Value: strconv.FormatUint(conn.Cid, 10),
		}); e != nil {
		r.ObserveFields(gatewayFields(conn), e.labels)
	}
}
