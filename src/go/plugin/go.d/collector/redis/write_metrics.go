// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"math"
	"slices"
	"strconv"
	"time"
)

// writeMetrics publishes one collection. Values the server did not report are not written, which leaves gaps.
func (c *Collector) writeMetrics(info *serverInfo, latencies []time.Duration, now time.Time) {
	c.metrics.writeFields(info)
	c.metrics.writeRatios(info)
	c.metrics.writePingLatency(latencies)
	c.metrics.writeLastSave(info, now)
	if c.wasReplica {
		c.metrics.writeMasterLink(info)
	}
	if c.usedAOF {
		c.metrics.writeAOFSizes(info)
	}
	c.metrics.writeCommands(info.commands)
	c.metrics.writeDatabases(info.databases)
}

func (mx *collectorMetrics) writeFields(info *serverInfo) {
	for field, gauge := range mx.gauges {
		if v, ok := info.number(field); ok {
			gauge.Observe(v)
		}
	}
	for field, counter := range mx.counters {
		if v, ok := info.number(field); ok {
			counter.ObserveTotal(v)
		}
	}
}

func (mx *collectorMetrics) writeRatios(info *serverInfo) {
	if ratio, ok := info.decimal("mem_fragmentation_ratio"); ok {
		mx.memFragmentationRatio.Observe(ratio)
	}
	if rate, ok := info.keyspaceHitRate(); ok {
		mx.keyspaceHitRate.Observe(math.Trunc(rate * precision))
	}
}

func (mx *collectorMetrics) writePingLatency(latencies []time.Duration) {
	if len(latencies) == 0 {
		return
	}
	var sum int64
	for _, latency := range latencies {
		sum += latency.Microseconds()
	}
	mx.pingMin.Observe(float64(slices.Min(latencies).Microseconds()))
	mx.pingMax.Observe(float64(slices.Max(latencies).Microseconds()))
	mx.pingAvg.Observe(float64(sum / int64(len(latencies))))
}

func (mx *collectorMetrics) writeLastSave(info *serverInfo, now time.Time) {
	switch info.fields["rdb_last_bgsave_status"] {
	case "":
	case "ok":
		mx.rdbLastSaveFailed.Observe(0)
	default:
		mx.rdbLastSaveFailed.Observe(1)
	}

	if savedAt, err := strconv.ParseInt(info.fields["rdb_last_save_time"], 10, 64); err == nil {
		mx.rdbLastSaveAge.Observe(math.Trunc(now.Sub(time.Unix(savedAt, 0)).Seconds()))
	}
}

func (mx *collectorMetrics) writeMasterLink(info *serverInfo) {
	lastIO, hasLastIO := info.number("master_last_io_seconds_ago")
	if hasLastIO {
		mx.masterLastIO.Observe(lastIO)
	}

	status := info.fields["master_link_status"]
	switch status {
	case "":
	case "up", "down":
		mx.masterLinkStatus.Enable(status)
	default:
		mx.masterLinkStatus.Enable() // neither up nor down
	}

	if downSince, ok := info.number("master_link_down_since_seconds"); ok {
		mx.masterLinkDownSince.Observe(downSince)
	} else if status == "up" && hasLastIO {
		// Servers report the duration only while the link is down.
		mx.masterLinkDownSince.Observe(0)
	}
}

func (mx *collectorMetrics) writeAOFSizes(info *serverInfo) {
	if v, ok := info.number("aof_current_size"); ok {
		mx.aofCurrentSize.Observe(v)
	}
	if v, ok := info.number("aof_base_size"); ok {
		mx.aofBaseSize.Observe(v)
	}
}

func (mx *collectorMetrics) writeCommands(commands []commandStats) {
	for _, cmd := range commands {
		metrics := mx.command(cmd.name)
		metrics.calls.ObserveTotal(cmd.calls)
		if cmd.timed {
			metrics.usec.ObserveTotal(cmd.usec)
			metrics.usecPerCall.Observe(cmd.usecPerCall)
		}
	}
}

func (mx *collectorMetrics) writeDatabases(databases []databaseStats) {
	for _, db := range databases {
		metrics := mx.database(db.name)
		metrics.keys.Observe(db.keys)
		metrics.expires.Observe(db.expires)
	}
}
