// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeServer(res *pollResult) {
	m, inv := &c.metrics, &c.inventory
	m.health.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{"ok": res.healthy, "error": !res.healthy},
	}, inv.server)

	if res.server == nil {
		m.server.observeGap(inv.server)
	} else {
		m.server.ObserveFields(serverFields(res.server), inv.server)
	}
	for path, labels := range inv.endpoints {
		if res.server == nil {
			m.endpoint.observeGap(labels)
		} else {
			requests := float64(res.server.HTTPReqStats[path])
			m.endpoint.ObservePoint(metrix.MeasureSetPoint{
				Values: []float64{requests},
			}, labels)
		}
	}
	if res.jetStream == nil {
		m.jetStream.observeGap(inv.server)
	} else {
		m.jetStream.ObserveFields(jetStreamFields(res.jetStream), inv.server)
	}
}

func serverFields(v *varzResponse) map[string]float64 {
	uptime, _ := parseUptime(v.Uptime)
	return map[string]float64{
		"uptime":            uptime.Seconds(),
		"in_msgs":           float64(v.InMsgs),
		"out_msgs":          float64(v.OutMsgs),
		"in_bytes":          float64(v.InBytes),
		"out_bytes":         float64(v.OutBytes),
		"connections":       float64(v.Connections),
		"total_connections": float64(v.TotalConnections),
		"cpu":               float64(int64(v.CPU)),
		"mem":               float64(v.Mem),
	}
}

func jetStreamFields(v *jszResponse) map[string]float64 {
	// Both status flags must be unavailable when /jsz fails.
	disabled := 0.0
	if v.Disabled {
		disabled = 1
	}
	return map[string]float64{
		"disabled":     disabled,
		"enabled":      1 - disabled,
		"streams":      float64(v.Streams),
		"consumers":    float64(v.Consumers),
		"bytes":        float64(v.Bytes),
		"messages":     float64(v.Messages),
		"memory":       float64(v.Memory),
		"storage":      float64(v.Store),
		"api_total":    float64(v.Api.Total),
		"api_errors":   float64(v.Api.Errors),
		"api_inflight": float64(v.Api.Inflight),
	}
}

func accountFields(a accountInfo) map[string]float64 {
	return map[string]float64{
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

func routeFields(r routeInfo) map[string]float64 {
	return map[string]float64{
		"in_bytes":      float64(r.InBytes),
		"out_bytes":     float64(r.OutBytes),
		"in_msgs":       float64(r.InMsgs),
		"out_msgs":      float64(r.OutMsgs),
		"subscriptions": float64(r.NumSubs),
	}
}

func gatewayFields(conn connectionInfo) map[string]float64 {
	uptime, _ := parseUptime(conn.Uptime)
	return map[string]float64{
		"in_bytes":      float64(conn.InBytes),
		"out_bytes":     float64(conn.OutBytes),
		"in_msgs":       float64(conn.InMsgs),
		"out_msgs":      float64(conn.OutMsgs),
		"subscriptions": float64(conn.NumSubs),
		"uptime":        uptime.Seconds(),
	}
}

func leafFields(leaf leafInfo) map[string]float64 {
	rtt, _ := time.ParseDuration(leaf.RTT)
	return map[string]float64{
		"in_bytes":      float64(leaf.InBytes),
		"out_bytes":     float64(leaf.OutBytes),
		"in_msgs":       float64(leaf.InMsgs),
		"out_msgs":      float64(leaf.OutMsgs),
		"subscriptions": float64(leaf.NumSubs),
		"rtt":           float64(rtt.Microseconds()),
	}
}

func parseUptime(uptime string) (time.Duration, error) {
	// https://github.com/nats-io/nats-server/blob/v2.10.24/server/monitor.go#L1354

	var duration time.Duration
	var num strings.Builder

	for i := 0; i < len(uptime); i++ {
		ch := uptime[i]
		if ch >= '0' && ch <= '9' {
			num.WriteByte(ch)
			continue
		}

		if num.Len() == 0 {
			return 0, fmt.Errorf("invalid format: unit '%c' without number", ch)
		}

		n, err := strconv.Atoi(num.String())
		if err != nil {
			return 0, fmt.Errorf("invalid number in duration: %s", num.String())
		}

		switch ch {
		case 'y':
			duration += time.Duration(n) * 365 * 24 * time.Hour
		case 'd':
			duration += time.Duration(n) * 24 * time.Hour
		case 'h':
			duration += time.Duration(n) * time.Hour
		case 'm':
			duration += time.Duration(n) * time.Minute
		case 's':
			duration += time.Duration(n) * time.Second
		default:
			return 0, fmt.Errorf("invalid unit in duration: %c", ch)
		}
		num.Reset()
	}

	if num.Len() > 0 {
		return 0, fmt.Errorf("invalid format: number without unit at end")
	}

	return duration, nil
}
