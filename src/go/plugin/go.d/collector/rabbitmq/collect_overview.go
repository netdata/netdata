// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *metrics) writeOverview(resp *apiOverviewResp, labels metrix.LabelSet) {
	m.overview.ObserveFields(map[string]metrix.SampleValue{
		"ready":          float64(resp.QueueTotals.MessagesReady),
		"unacknowledged": float64(resp.QueueTotals.MessagesUnacknowledged),
		"channels":       float64(resp.ObjectTotals.Channels),
		"consumers":      float64(resp.ObjectTotals.Consumers),
		"connections":    float64(resp.ObjectTotals.Connections),
		"queues":         float64(resp.ObjectTotals.Queues),
		"exchanges":      float64(resp.ObjectTotals.Exchanges),
	}, labels)

	churn := resp.ChurnRates
	m.churn.ObserveTotalFields(map[string]metrix.SampleValue{
		"connection_created": float64(churn.ConnectionCreated),
		"connection_closed":  float64(churn.ConnectionClosed),
		"channel_created":    float64(churn.ChannelCreated),
		"channel_closed":     float64(churn.ChannelClosed),
		"queue_created":      float64(churn.QueueCreated),
		"queue_deleted":      float64(churn.QueueDeleted),
		"queue_declared":     float64(churn.QueueDeclared),
	}, labels)

	totals := resp.MessageStats.counters()
	totals["publish_in"] = float64(resp.MessageStats.PublishIn)
	totals["publish_out"] = float64(resp.MessageStats.PublishOut)
	totals["deliver_no_ack"] = float64(resp.MessageStats.DeliverNoAck)
	totals["get_empty"] = float64(resp.MessageStats.GetEmpty)
	totals["deliver_get"] = float64(resp.MessageStats.DeliverGet)
	m.messages.ObserveTotalFields(totals, labels)
}
