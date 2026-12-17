// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"bufio"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The scoreboard has a character for every worker slot, so its line can be longer than a scanner accepts by default.
func TestParseServerStatus_LargeScoreboard(t *testing.T) {
	const openSlots = bufio.MaxScanTokenSize

	status, err := parseServerStatus(strings.NewReader("BusyWorkers: 3\n" +
		"Scoreboard: _SSRRRWWWWKKKKKDDDDDDCCCCCCCLLLLLLLLGGGGGGGGGIIIIIIIIII" + strings.Repeat(".", openSlots) + "\n" +
		"IdleWorkers: 1\n"))
	require.NoError(t, err)

	assert.Equal(t, new(int64(3)), status.busyWorkers)
	assert.Equal(t, new(int64(1)), status.idleWorkers)

	require.NotNil(t, status.scoreboard)
	slots := make(map[string]int64)
	for _, state := range workerSlotStates {
		slots[state.name] = status.scoreboard[state.symbol]
	}
	assert.Equal(t, map[string]int64{
		"waiting":      1,
		"starting":     2,
		"reading":      3,
		"sending":      4,
		"keepalive":    5,
		"dns_lookup":   6,
		"closing":      7,
		"logging":      8,
		"finishing":    9,
		"idle_cleanup": 10,
		"open":         openSlots,
	}, slots)
}

func TestParseServerStatus_InvalidValues(t *testing.T) {
	tests := map[string]string{
		"not a number":         "BusyWorkers: unknown",
		"no value":             "BusyWorkers:",
		"fraction":             "Uptime: 1.5",
		"average, not finite":  "ReqPerSec: NaN",
		"average, infinite":    "BytesPerSec: -Inf",
		"average, too large":   "BytesPerReq: 1e14",
		"field without values": "BusyWorkers",
	}

	for name, line := range tests {
		t.Run(name, func(t *testing.T) {
			status, err := parseServerStatus(strings.NewReader(line + "\nIdleWorkers: 1\n"))
			require.NoError(t, err)
			assert.Equal(t, &serverStatus{idleWorkers: new(int64(1))}, status)
		})
	}
}
