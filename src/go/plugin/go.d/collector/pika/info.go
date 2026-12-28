// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// serverInfo has the values of an INFO reply that Netdata uses.
type serverInfo struct {
	version  string
	fields   map[string]float64 // chartedGauges and chartedCounters
	commands []commandCalls
	keys     []keyCounts
}

type commandCalls struct {
	command string
	calls   float64
}

// keyCounts is the result of the last key scan for one data type in one database.
type keyCounts struct {
	db       string
	dataType string // in lower case
	keys     float64
	expires  float64 // the part of keys that has an expiration time
	invalid  float64 // expired or deleted, but still on disk
}

// chartedGauges and chartedCounters are the INFO fields that the charts show.
var (
	chartedGauges = []string{
		"connected_clients",
		"connected_slaves", // only when the server is a master
		"uptime_in_seconds",
		"used_memory",
	}
	chartedCounters = []string{
		"total_commands_processed",
		"total_connections_received",
	}
)

var chartedFields = slices.Concat(chartedGauges, chartedCounters)

const sectionCommandCalls = "# Command_Exec_Count"

// parseInfo reads the INFO reply (InfoCmd in https://github.com/OpenAtomFoundation/pikiwidb/blob/v3.5.6/src/pika_admin.cc).
// Values that it can't read stay out of the result.
func parseInfo(reply string) *serverInfo {
	info := &serverInfo{
		fields: make(map[string]float64, len(chartedFields)),
	}

	var section string
	for line := range strings.Lines(reply) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			section = line
			continue
		}

		name, value, ok := strings.Cut(line, ":")
		switch {
		case !ok:
			// Of the lines without a colon, only the key counts are used. An empty line follows the ones of each database.
			if counts, ok := parseKeyCounts(line); ok {
				info.keys = append(info.keys, counts)
			}
		case section == sectionCommandCalls:
			if calls, ok := parseNumber(value); ok {
				info.commands = append(info.commands, commandCalls{
					command: name,
					calls:   calls,
				})
			}
		case name == "pika_version":
			info.version = value
		case slices.Contains(chartedFields, name):
			if v, ok := parseNumber(value); ok {
				info.fields[name] = v
			}
		}
	}
	return info
}

// db0 Strings_keys=10, expires=2, invalid_keys=1
var reKeyCounts = regexp.MustCompile(
	`^(db\d+) (Strings|Hashes|Lists|Zsets|Sets)_keys=(\d+), expires=(\d+), invalid_keys=(\d+)$`,
)

func parseKeyCounts(line string) (keyCounts, bool) {
	match := reKeyCounts.FindStringSubmatch(line)
	if match == nil {
		return keyCounts{}, false
	}
	var values [3]float64
	for i, s := range match[3:] {
		v, ok := parseNumber(s)
		if !ok {
			return keyCounts{}, false
		}
		values[i] = v
	}
	return keyCounts{
		db:       match[1],
		dataType: strings.ToLower(match[2]),
		keys:     values[0],
		expires:  values[1],
		invalid:  values[2],
	}, true
}

func parseNumber(s string) (float64, bool) {
	v, err := strconv.ParseUint(s, 10, 64)
	return float64(v), err == nil
}
