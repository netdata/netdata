// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProfile(t *testing.T) {
	tests := map[string]struct {
		output string
		want   profile
	}{
		"system calls": {
			output: `
syscall_openat_count:                                                         6
syscall_openat_time:                                                         41
syscall_asys_pread_count:                                                     1
syscall_asys_pread_time:                                                     73
syscall_asys_pread_idle:                                                      0
syscall_asys_pread_bytes:                                                     4
`,
			want: profile{
				syscallCalls: callTotals{
					"openat":     6,
					"asys_pread": 1,
				},
				syscallBytes: callTotals{
					"asys_pread": 4,
				},
				smb2Calls:    callTotals{},
				smb2BytesIn:  callTotals{},
				smb2BytesOut: callTotals{},
			},
		},
		"SMB2 calls": {
			output: `
smb2_read_count:                                                              1
smb2_read_time:                                                             112
smb2_read_idle:                                                               0
smb2_read_inbytes:                                                          113
smb2_read_outbytes:                                                          84
smb2_write_count:                                                             0
smb2_write_time:                                                              0
smb2_write_idle:                                                              0
smb2_write_inbytes:                                                           0
smb2_write_outbytes:                                                          0
`,
			want: profile{
				syscallCalls: callTotals{},
				syscallBytes: callTotals{},
				smb2Calls: callTotals{
					"read":  1,
					"write": 0,
				},
				smb2BytesIn: callTotals{
					"read":  113,
					"write": 0,
				},
				smb2BytesOut: callTotals{
					"read":  84,
					"write": 0,
				},
			},
		},
		"failed calls and durations of Samba 4.23": {
			output: `
smb2_read_count:                                                              9
smb2_read_failed_count:                                                       2
smb2_read_time:                                                             640
smb2_read_idle:                                                               0
smb2_read_inbytes:                                                         1017
smb2_read_outbytes:                                                         756
smb2_read_buckets:                                            7,2,0,0,0,0,0,0,0,0
`,
			want: profile{
				syscallCalls: callTotals{},
				syscallBytes: callTotals{},
				smb2Calls: callTotals{
					"read": 9,
				},
				smb2BytesIn: callTotals{
					"read": 1017,
				},
				smb2BytesOut: callTotals{
					"read": 756,
				},
			},
		},
		"counters without a chart and unreadable totals": {
			output: `
**** SMBD loop ****************************************************************
connect_count:                                                               12
statcache_lookups_count:                                                     30
syscall_close_count:
syscall_read_count:                                                          -1
syscall_open_count:                                                           7
`,
			want: profile{
				syscallCalls: callTotals{
					"open": 7,
				},
				syscallBytes: callTotals{},
				smb2Calls:    callTotals{},
				smb2BytesIn:  callTotals{},
				smb2BytesOut: callTotals{},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseProfile([]byte(test.output))
			require.NoError(t, err)

			assert.Equal(t, &test.want, got)
		})
	}
}

func TestParseProfile_NoCounters(t *testing.T) {
	tests := map[string]string{
		"no output":                      "",
		"only counters without a chart":  "connect_count: 1\nsyscall_open_time: 2\nsmb2_read_idle: 3\n",
		"only counters without a number": "syscall_open_count\nsmb2_read_count: many\n",
	}

	for name, output := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseProfile([]byte(output))

			assert.ErrorIs(t, err, errNoCounters)
		})
	}
}
