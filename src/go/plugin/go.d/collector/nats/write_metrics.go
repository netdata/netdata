// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeServer writes the readings of the charts that always exist. An endpoint without a response gets gaps.
func (c *Collector) writeServer(res *pollResult) {
	m, server := &c.metrics, c.server

	m.health.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{"ok": res.healthy, "error": !res.healthy},
	}, server.labelSet)

	if res.varz != nil {
		m.server.ObserveFields(serverFields(res.varz), server.labelSet)
		for path, labels := range server.endpoints {
			m.httpEndpoint.ObservePoint(metrix.MeasureSetPoint{
				Values: []metrix.SampleValue{float64(res.varz.HTTPReqStats[path])},
			}, labels)
		}
	} else {
		m.server.observeGap(server.labelSet)
		for _, labels := range server.endpoints {
			m.httpEndpoint.observeGap(labels)
		}
	}

	if res.jetStream != nil {
		m.jetStream.ObserveFields(jetStreamFields(res.jetStream), server.labelSet)
	} else {
		m.jetStream.observeGap(server.labelSet)
	}
}

func serverFields(v *varzResponse) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"uptime":            uptimeSeconds(v.Uptime),
		"in_msgs":           float64(v.InMsgs),
		"out_msgs":          float64(v.OutMsgs),
		"in_bytes":          float64(v.InBytes),
		"out_bytes":         float64(v.OutBytes),
		"connections":       float64(v.Connections),
		"total_connections": float64(v.TotalConnections),
		"cpu":               math.Trunc(v.CPU),
		"mem":               float64(v.Mem),
	}
}

func jetStreamFields(v *jszResponse) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"enabled":      flag(!v.Disabled),
		"disabled":     flag(v.Disabled),
		"streams":      float64(v.Streams),
		"consumers":    float64(v.Consumers),
		"bytes":        float64(v.Bytes),
		"messages":     float64(v.Messages),
		"memory":       float64(v.Memory),
		"storage":      float64(v.Storage),
		"api_total":    float64(v.API.Total),
		"api_errors":   float64(v.API.Errors),
		"api_inflight": float64(v.API.Inflight),
	}
}

func (c *Collector) writeAccounts(accounts []accountInfo, mode pollMode) {
	for i := range accounts {
		a := &accounts[i]
		c.writeEntity(&c.metrics.accounts, mode, []metrix.Label{
			{Key: "account", Value: a.Account},
		}, accountFields(a))
	}
}

func accountFields(a *accountInfo) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"connections":       float64(a.Conns),
		"total_connections": float64(a.TotalConns),
		"subscriptions":     float64(a.NumSubs),
		"leaf_nodes":        float64(a.LeafNodes),
		"slow_consumers":    float64(a.SlowConsumers),
		"received_bytes":    float64(a.Received.Bytes),
		"received_msgs":     float64(a.Received.Msgs),
		"sent_bytes":        float64(a.Sent.Bytes),
		"sent_msgs":         float64(a.Sent.Msgs),
	}
}

func (c *Collector) writeRoutes(routes []routeInfo, mode pollMode) {
	for i := range routes {
		r := &routes[i]
		c.writeEntity(&c.metrics.routes, mode, []metrix.Label{
			{Key: "route_id", Value: strconv.FormatUint(r.ID, 10)},
			{Key: "remote_id", Value: r.RemoteID},
		}, routeFields(r))
	}
}

func routeFields(r *routeInfo) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"in_bytes":      float64(r.InBytes),
		"out_bytes":     float64(r.OutBytes),
		"in_msgs":       float64(r.InMsgs),
		"out_msgs":      float64(r.OutMsgs),
		"subscriptions": float64(r.NumSubs),
	}
}

func (c *Collector) writeGateways(gateways *gatewayzResponse, mode pollMode) {
	for remote, gw := range gateways.OutboundGateways {
		c.writeGatewayConn(&c.metrics.outbound, mode, gateways.Name, remote, gw.Connection)
	}
	for remote, conns := range gateways.InboundGateways {
		for _, gw := range conns {
			c.writeGatewayConn(&c.metrics.inbound, mode, gateways.Name, remote, gw.Connection)
		}
	}
}

func (c *Collector) writeGatewayConn(
	group *entityGroup,
	mode pollMode,
	gateway, remoteGateway string,
	conn *gatewayConnInfo,
) {
	if conn == nil {
		return
	}
	c.writeEntity(group, mode, []metrix.Label{
		{Key: "gateway", Value: gateway},
		{Key: "remote_gateway", Value: remoteGateway},
		{Key: "cid", Value: strconv.FormatUint(conn.ID, 10)},
	}, gatewayFields(conn))
}

func gatewayFields(conn *gatewayConnInfo) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"in_bytes":      float64(conn.InBytes),
		"out_bytes":     float64(conn.OutBytes),
		"in_msgs":       float64(conn.InMsgs),
		"out_msgs":      float64(conn.OutMsgs),
		"subscriptions": float64(conn.NumSubs),
		"uptime":        uptimeSeconds(conn.Uptime),
	}
}

func (c *Collector) writeLeafNodes(leafNodes []leafNodeInfo, mode pollMode) {
	for i := range leafNodes {
		l := &leafNodes[i]
		c.writeEntity(&c.metrics.leafNodes, mode, []metrix.Label{
			{Key: "remote_name", Value: l.Name},
			{Key: "account", Value: l.Account},
			{Key: "ip", Value: l.IP},
			{Key: "port", Value: strconv.Itoa(l.Port)},
		}, leafNodeFields(l))
	}
}

func leafNodeFields(l *leafNodeInfo) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"in_bytes":      float64(l.InBytes),
		"out_bytes":     float64(l.OutBytes),
		"in_msgs":       float64(l.InMsgs),
		"out_msgs":      float64(l.OutMsgs),
		"subscriptions": float64(l.NumSubs),
		"rtt":           rttMicroseconds(l.RTT),
	}
}

func flag(v bool) metrix.SampleValue {
	if v {
		return 1
	}
	return 0
}

// uptimeSeconds returns NaN, a gap in the chart, for an uptime that it cannot parse.
func uptimeSeconds(s string) metrix.SampleValue {
	uptime, err := parseUptime(s)
	if err != nil {
		return math.NaN()
	}
	return uptime.Seconds()
}

// rttMicroseconds returns NaN, a gap in the chart, for a round-trip time that it cannot parse.
func rttMicroseconds(s string) metrix.SampleValue {
	rtt, err := time.ParseDuration(s)
	if err != nil {
		return math.NaN()
	}
	return float64(rtt.Microseconds())
}

// parseUptime parses the uptime format of NATS, such as "1y2d3h4m5s". Unlike time.ParseDuration, it has years of 365
// days and days: https://github.com/nats-io/nats-server/blob/v2.10.24/server/monitor.go#L1354
func parseUptime(s string) (time.Duration, error) {
	var days int
	rest := s
	for _, unit := range []struct {
		suffix string
		days   int
	}{
		{suffix: "y", days: 365},
		{suffix: "d", days: 1},
	} {
		number, after, ok := strings.Cut(rest, unit.suffix)
		if !ok {
			continue
		}
		n, err := strconv.Atoi(number)
		if err != nil {
			return 0, fmt.Errorf("invalid uptime %q: %w", s, err)
		}
		days += n * unit.days
		rest = after
	}

	uptime, err := time.ParseDuration(rest)
	if err != nil {
		return 0, fmt.Errorf("invalid uptime %q: %w", s, err)
	}
	return time.Duration(days)*24*time.Hour + uptime, nil
}
