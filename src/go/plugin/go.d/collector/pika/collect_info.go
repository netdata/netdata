// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"math"
	"strconv"
	"strings"
)

// Check passes nil and stops at the first numeric property. Even uncharted fields
// such as arch_bits count for detection, but only charted values enter the store.
func parseInfo(reply string, metrics *collectorMetrics) bool {
	var section string
	var found bool
	for line := range strings.Lines(reply) {
		line = strings.TrimSpace(line)
		if line == "" {
			section = ""
			continue
		}
		if strings.HasPrefix(line, "#") {
			// Pika includes comments such as "# Time:..." before the database rows.
			if !strings.HasPrefix(line, "# Time:") && line != "# Start async statistics" {
				section = line
			}
			continue
		}

		if section == "# Keyspace" {
			row, ok := parseKeyspace(line)
			if !ok {
				continue
			}
			if metrics == nil {
				return true
			}
			db := metrics.database(row.id)
			db.keys.Observe(row.keys)
			db.expires.Observe(row.expires)
			db.invalid.Observe(row.invalid)
			found = true
			continue
		}

		field, raw, ok := strings.Cut(line, ":")
		if !ok || field == "" || raw == "" || strings.HasPrefix(field, "db") {
			continue
		}
		// INFO also contains text properties such as version strings and flags.
		if (raw[0] < '0' || raw[0] > '9') && raw[0] != '-' && raw[0] != '+' {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		if metrics == nil {
			return true
		}
		found = true
		if section == "# Command_Exec_Count" {
			metrics.commandCalls(field).ObserveTotal(value)
		} else {
			metrics.writeField(field, value)
		}
	}
	return found
}

type keyspaceRow struct {
	id      keyspaceID
	keys    float64
	expires float64
	invalid float64
}

// db0 Strings_keys=10, expires=2, invalid_keys=1
func parseKeyspace(line string) (keyspaceRow, bool) {
	db, value, ok := strings.Cut(line, " ")
	if !ok || !strings.HasPrefix(db, "db") {
		return keyspaceRow{}, false
	}
	kind, value, ok := strings.Cut(value, "_keys=")
	if !ok {
		return keyspaceRow{}, false
	}
	kind = strings.ToLower(kind)
	switch kind {
	case "strings", "hashes", "lists", "zsets", "sets":
	default:
		return keyspaceRow{}, false
	}

	keys, rest, ok := strings.Cut(value, ", expires=")
	if !ok {
		return keyspaceRow{}, false
	}
	expires, invalid, ok := strings.Cut(rest, ", invalid_keys=")
	if !ok {
		return keyspaceRow{}, false
	}
	numKeys, errKeys := strconv.ParseUint(keys, 10, 64)
	numExpires, errExpires := strconv.ParseUint(expires, 10, 64)
	numInvalid, errInvalid := strconv.ParseUint(invalid, 10, 64)
	if errKeys != nil || errExpires != nil || errInvalid != nil {
		return keyspaceRow{}, false
	}
	return keyspaceRow{
		id: keyspaceID{
			db:       db,
			dataType: kind,
		},
		keys:    float64(numKeys),
		expires: float64(numExpires),
		invalid: float64(numInvalid),
	}, true
}
