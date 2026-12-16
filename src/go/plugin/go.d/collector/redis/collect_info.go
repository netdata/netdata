// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Only fields that depend on other parts of the reply need to wait until
// the whole INFO document has been read.
type infoSample struct {
	hits, misses                  string
	aofCurrent, aofBase           string
	lastIO, linkStatus, downSince string
}

// parseInfo reads INFO ALL. A probe remembers the same capabilities as a poll
// but runs outside a metric-store cycle and writes no observations.
func (c *Collector) parseInfo(info string, probe bool) {
	var section string
	var garnetSamplingDisabled bool
	var sample infoSample

	for line := range strings.Lines(info) {
		line = strings.TrimSpace(line)
		if line == "" {
			section = ""
			continue
		}
		if strings.HasPrefix(line, "#") {
			// Some servers use different casing, e.g. Kvrocks reports CommandStats.
			section = strings.ToLower(line)
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok || field == "" || value == "" {
			continue
		}

		switch {
		case c.server == "garnet" && field == "monitor_task":
			// Without periodic sampling Garnet's Stats and Clients are placeholders.
			garnetSamplingDisabled = value == "disabled"
			continue
		case garnetSamplingDisabled && (section == "# stats" || section == "# clients"):
			continue
		case field == "aof_enabled":
			c.seenAOF = c.seenAOF || value == "1"
		case field == "master_last_io_seconds_ago":
			sample.lastIO = value
		case probe:
			continue
		case section == "# commandstats":
			c.collectCommandstatsProperty(field, value)
		case section == "# keyspace":
			c.collectKeyspaceProperty(field, value)
		default:
			if c.server == "garnet" {
				if mapped, ok := garnetFieldMap[field]; ok {
					field = mapped
				}
			}
			sample.observeField(c.metrics, field, value)
		}
	}

	lastIO, haveLastIO := parseNumber(sample.lastIO)
	c.seenReplica = c.seenReplica || haveLastIO
	if probe {
		return
	}

	mx := c.metrics
	if haveLastIO {
		mx.lastIO.Observe(lastIO)
	}
	if c.seenReplica {
		mx.observeLink(sample.linkStatus, sample.downSince, haveLastIO)
	}
	// Sizes can precede aof_enabled or appear when AOF has never been enabled.
	if c.seenAOF {
		if v, ok := parseNumber(sample.aofCurrent); ok {
			mx.aofCurrentSize.Observe(v)
		}
		if v, ok := parseNumber(sample.aofBase); ok {
			mx.aofBaseSize.Observe(v)
		}
	}
	if sample.hits != "" && sample.misses != "" {
		hits, errHits := strconv.ParseInt(sample.hits, 10, 64)
		misses, errMisses := strconv.ParseInt(sample.misses, 10, 64)
		if errHits == nil && errMisses == nil {
			mx.hitRate.Observe(math.Trunc(keyspaceHitRate(hits, misses) * precision))
		}
	}
}

func (s *infoSample) observeField(mx *collectorMetrics, field, value string) {
	switch field {
	case "keyspace_hits":
		s.hits = value
	case "keyspace_misses":
		s.misses = value
	case "aof_current_size":
		s.aofCurrent = value
	case "aof_base_size":
		s.aofBase = value
	case "master_link_status":
		s.linkStatus = value
	case "master_link_down_since_seconds":
		s.downSince = value
	case "rdb_last_bgsave_status":
		if value == "ok" {
			mx.lastSaveStatus.Observe(0)
		} else {
			mx.lastSaveStatus.Observe(1)
		}
	case "rdb_last_save_time":
		if v, err := strconv.ParseInt(value, 10, 64); err == nil {
			mx.lastSaveAge.Observe(math.Trunc(time.Since(time.Unix(v, 0)).Seconds()))
		}
	default:
		mx.observeNumeric(field, value)
	}
}

func (mx *collectorMetrics) observeLink(status, downSince string, haveLastIO bool) {
	switch status {
	case "up", "down":
		mx.masterLinkStatus.Enable(status)
	case "":
	default:
		// Unrecognized link states have neither the up nor the down flag.
		mx.masterLinkStatus.Enable()
	}
	if v, ok := parseNumber(downSince); ok {
		mx.masterLinkDownSince.Observe(v)
	} else if status == "up" && haveLastIO {
		// A missing duration is zero only for an explicitly healthy link.
		mx.masterLinkDownSince.Observe(0)
	}
}

func (mx *collectorMetrics) observeNumeric(field, value string) {
	if gauge, ok := mx.gauges[field]; ok {
		if field == "rdb_current_bgsave_time_sec" && value == "-1" {
			// No background save is running.
			gauge.Observe(0)
		} else if v, ok := parseNumber(value); ok {
			gauge.Observe(v)
		}
	} else if counter, ok := mx.counters[field]; ok {
		if field == "rejected_connections" && value == "-1" {
			// Dragonfly does not measure this counter.
			return
		}
		if v, ok := parseNumber(value); ok {
			counter.ObserveTotal(v)
		}
	}
}

func (c *Collector) collectKeyspaceProperty(db, value string) {
	// keys=4,expires=0,avg_ttl=0
	keys, rest, ok := cutCount(value, "keys=")
	if !ok {
		return
	}
	expires, _, ok := cutCount(rest, "expires=")
	if !ok {
		return
	}
	metrics := c.metrics.database(db)
	metrics.keys.Observe(keys)
	metrics.expires.Observe(expires)
}

func (c *Collector) collectCommandstatsProperty(field, value string) {
	cmd, ok := strings.CutPrefix(field, "cmdstat_")
	if !ok || cmd == "" {
		return
	}
	// calls=2,usec=29,usec_per_call=14.50[,rejected_calls=...]
	calls, rest, ok := cutCount(value, "calls=")
	if !ok {
		return
	}
	usec, rest, ok := cutCount(rest, "usec=")
	if !ok {
		return
	}
	perCall, ok := strings.CutPrefix(rest, "usec_per_call=")
	if !ok {
		return
	}
	perCall, _, _ = strings.Cut(perCall, ",")
	avg, ok := parseNumber(perCall)
	if !ok || avg < 0 {
		return
	}
	metrics := c.metrics.command(cmd)
	metrics.calls.ObserveTotal(calls)
	// Garnet reports literal zero timing fields, not measured execution times.
	if c.server == "garnet" {
		return
	}
	metrics.usec.ObserveTotal(usec)
	metrics.usecPerCall.Observe(avg)
}

// cutCount consumes one unsigned field in a comma-separated INFO property.
func cutCount(value, prefix string) (float64, string, bool) {
	value, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return 0, "", false
	}
	count, rest, _ := strings.Cut(value, ",")
	n, err := strconv.ParseUint(count, 10, 64)
	return float64(n), rest, err == nil
}

// INFO decimal fields use fixed-point values with a matching chart divisor.
func parseNumber(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	if strings.Contains(value, ".") {
		v *= precision
	}
	return math.Trunc(v), !math.IsNaN(v) && !math.IsInf(v, 0)
}

func keyspaceHitRate(hits, misses int64) float64 {
	if hits+misses == 0 {
		return 0
	}
	return float64(hits) * 100 / float64(hits+misses)
}
