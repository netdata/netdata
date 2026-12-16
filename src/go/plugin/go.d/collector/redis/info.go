// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"math"
	"strconv"
	"strings"
)

// serverInfo is what one collection read with INFO (https://redis.io/commands/info).
type serverInfo struct {
	fields    map[string]string // as reported, except for the fields that normalize changes
	commands  []commandStats
	databases []databaseStats
}

type commandStats struct {
	name        string
	calls       float64
	usec        float64
	usecPerCall float64 // multiplied by precision
	timed       bool    // whether the server measures execution times
}

type databaseStats struct {
	name    string
	keys    float64
	expires float64
}

// parseInfo reads the INFO replies of one collection. Fields and properties it can't read stay out of the result.
func parseInfo(server string, replies ...string) *serverInfo {
	info := &serverInfo{
		fields: make(map[string]string, 256), // replies have 120 to 240 fields
	}
	for _, reply := range replies {
		info.parseReply(server, reply)
	}
	info.normalize(server)
	return info
}

func (i *serverInfo) parseReply(server, reply string) {
	var section string
	for line := range strings.Lines(reply) {
		line = strings.TrimSpace(line)
		if line == "" {
			section = ""
			continue
		}
		if strings.HasPrefix(line, "#") {
			// Servers differ in case: Kvrocks has CommandStats, the others Commandstats.
			section = strings.ToLower(line)
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok || field == "" || value == "" {
			continue
		}

		switch section {
		case "# commandstats":
			if cmd, ok := parseCommandStats(field, value); ok {
				i.commands = append(i.commands, cmd)
			}
		case "# keyspace":
			if db, ok := parseDatabaseStats(field, value); ok {
				i.databases = append(i.databases, db)
			}
		case "# stats", "# clients":
			if server == serverGarnet && i.garnetSamplingDisabled() {
				continue
			}
			i.fields[field] = value
		default:
			i.fields[field] = value
		}
	}
}

// normalize replaces server-specific names and special values, so that a field means the same for every server.
func (i *serverInfo) normalize(server string) {
	if server == serverGarnet {
		i.normalizeGarnet()
	}
	// No background save is running.
	if i.fields["rdb_current_bgsave_time_sec"] == "-1" {
		i.fields["rdb_current_bgsave_time_sec"] = "0"
	}
	// Dragonfly does not count rejected connections.
	if i.fields["rejected_connections"] == "-1" {
		delete(i.fields, "rejected_connections")
	}
}

// number returns the value of a field with whole numbers.
func (i *serverInfo) number(field string) (float64, bool) {
	return parseNumber(i.fields[field], 1)
}

// decimal returns the value of a field with decimal numbers, multiplied by precision.
func (i *serverInfo) decimal(field string) (float64, bool) {
	return parseNumber(i.fields[field], precision)
}

// keyspaceHitRate returns the percentage of key lookups that found the key.
func (i *serverInfo) keyspaceHitRate() (float64, bool) {
	hits, err := strconv.ParseInt(i.fields["keyspace_hits"], 10, 64)
	if err != nil {
		return 0, false
	}
	misses, err := strconv.ParseInt(i.fields["keyspace_misses"], 10, 64)
	if err != nil {
		return 0, false
	}
	if hits+misses == 0 {
		return 0, true
	}
	return float64(hits) * 100 / float64(hits+misses), true
}

// parseCommandStats reads cmdstat_get:calls=2,usec=29,usec_per_call=14.50[,rejected_calls=0,failed_calls=0].
func parseCommandStats(field, value string) (commandStats, bool) {
	name, ok := strings.CutPrefix(field, "cmdstat_")
	if !ok || name == "" {
		return commandStats{}, false
	}
	calls, value, ok := cutCount(value, "calls=")
	if !ok {
		return commandStats{}, false
	}
	usec, value, ok := cutCount(value, "usec=")
	if !ok {
		return commandStats{}, false
	}
	value, ok = strings.CutPrefix(value, "usec_per_call=")
	if !ok {
		return commandStats{}, false
	}
	value, _, _ = strings.Cut(value, ",")
	usecPerCall, ok := parseNumber(value, precision)
	if !ok {
		return commandStats{}, false
	}
	return commandStats{
		name:        name,
		calls:       calls,
		usec:        usec,
		usecPerCall: usecPerCall,
		timed:       true,
	}, true
}

// parseDatabaseStats reads db0:keys=4,expires=0[,avg_ttl=0].
func parseDatabaseStats(field, value string) (databaseStats, bool) {
	keys, value, ok := cutCount(value, "keys=")
	if !ok {
		return databaseStats{}, false
	}
	expires, _, ok := cutCount(value, "expires=")
	if !ok {
		return databaseStats{}, false
	}
	return databaseStats{
		name:    field,
		keys:    keys,
		expires: expires,
	}, true
}

// cutCount reads the count after prefix and returns the properties that follow it.
func cutCount(properties, prefix string) (count float64, rest string, ok bool) {
	properties, ok = strings.CutPrefix(properties, prefix)
	if !ok {
		return 0, "", false
	}
	value, rest, _ := strings.Cut(properties, ",")
	n, err := strconv.ParseUint(value, 10, 64)
	return float64(n), rest, err == nil
}

// precision is the divisor that the charts of decimal values use.
const precision = 1000

// parseNumber returns the value multiplied by scale, without the decimals that remain. The text can't tell whether a
// value is decimal: Dragonfly and Kvrocks print a decimal value that happens to be whole without a decimal point.
func parseNumber(value string, scale float64) (float64, bool) {
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	v *= scale
	return math.Trunc(v), !math.IsNaN(v) && !math.IsInf(v, 0)
}
