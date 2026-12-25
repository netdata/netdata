// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseQueueSummary(t *testing.T) {
	tests := map[string]struct {
		output  string
		want    queueSummary
		wantErr error
	}{
		"many messages": {
			output: string(readFile(t, "testdata/postqueue.txt")),
			want: queueSummary{
				emails:  12991,
				sizeKiB: 132422,
			},
		},
		"one message smaller than 1 KiB": {
			output: "-- 0 Kbytes in 1 Request.\n",
			want: queueSummary{
				emails: 1,
			},
		},
		"empty queue": {
			output: "Mail queue is empty\n",
		},
		"no output": {
			wantErr: errNoQueueSummary,
		},
		"listing without a summary": {
			output:  "C8D768764AC!     250 Thu Dec 24 19:14:40  a@example.com\n",
			wantErr: errNoQueueSummary,
		},
		"summary before other output": {
			output:  "-- 30 Kbytes in 2 Requests.\npostqueue: warning\n",
			wantErr: errNoQueueSummary,
		},
		"size is not a number": {
			output:  "-- many Kbytes in 2 Requests.\n",
			wantErr: errNoQueueSummary,
		},
		"count is not a number": {
			output:  "-- 30 Kbytes in many Requests.\n",
			wantErr: errNoQueueSummary,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseQueueSummary([]byte(test.output))

			// The exact error also proves that no address from the output leaks into it.
			assert.Equal(t, test.wantErr, err)
			assert.Equal(t, test.want, got)
		})
	}
}
