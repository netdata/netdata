// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseInfo(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		want  serverInfo
	}{
		"empty": {
			want: serverInfo{
				fields: map[string]float64{},
			},
		},
		"values that are not counts": {
			reply: "used_memory:NaN\nuptime_in_seconds:-5\nconnected_clients:\nconnected_slaves:1\n" +
				"# Command_Exec_Count\nGET:bad\nSET:4\n" +
				"# Keyspace\ndb0 Strings_keys=bad, expires=0, invalid_keys=0\ndb0 Sets_keys=3, expires=2, invalid_keys=1\n",
			want: serverInfo{
				fields: map[string]float64{
					"connected_slaves": 1,
				},
				commands: []commandCalls{
					{command: "SET", calls: 4},
				},
				keys: []keyCounts{
					{db: "db0", dataType: "sets", keys: 3, expires: 2, invalid: 1},
				},
			},
		},
		// Pika 4 also counts stream keys, which have no charts, after another empty line.
		"stream keys": {
			reply: "# Keyspace\ndb0 Sets_keys=3, expires=2, invalid_keys=1\n\ndb0 Streams_keys=7, expires=0, invalid_keys=0\n\n" +
				"# Time:0\ndb1 Strings_keys=5, expires=0, invalid_keys=0\n",
			want: serverInfo{
				fields: map[string]float64{},
				keys: []keyCounts{
					{db: "db0", dataType: "sets", keys: 3, expires: 2, invalid: 1},
					{db: "db1", dataType: "strings", keys: 5},
				},
			},
		},
		// The names of commands are not INFO fields, and the section ends with its commands.
		"fields after the commands": {
			reply: "# Command_Exec_Count\nINFO:2\n\n# Commandstats\ninfo:calls=2, usec=5.67, usec_per_call=2.84\n\n" +
				"# Replication(MASTER)\nconnected_slaves:0\n",
			want: serverInfo{
				fields: map[string]float64{
					"connected_slaves": 0,
				},
				commands: []commandCalls{
					{command: "INFO", calls: 2},
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, &tc.want, parseInfo(tc.reply))
		})
	}
}
