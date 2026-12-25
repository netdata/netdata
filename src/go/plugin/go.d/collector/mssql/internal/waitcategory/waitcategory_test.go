// SPDX-License-Identifier: GPL-3.0-or-later

package waitcategory

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOf(t *testing.T) {
	tests := map[string]struct {
		waitType string
		want     string
	}{
		"exact name":                           {waitType: "WRITELOG", want: "Tran Log IO"},
		"name pattern":                         {waitType: "LCK_M_RIn_NL_LOW_PRIORITY", want: "Lock"},
		"exact name before the broker pattern": {waitType: "BROKER_RECEIVE_WAITFOR", want: "User Wait"},
		"trace client waiting for events":      {waitType: "TRACEWRITE", want: "Tracing"},
		"explicit delay":                       {waitType: "WAITFOR", want: "User Wait"},
		"exact name before the replica pattern": {
			waitType: "HADR_THROTTLE_LOG_RATE_GOVERNOR",
			want:     "Log Rate Governor",
		},
		"wait for free memory is not idle": {waitType: "SLEEP_BPOOL_STEAL", want: "Memory"},
		"hash table":                       {waitType: "HTBUILD", want: "Parallelism"},
		"web request is not a hash table":  {waitType: "HTTP_STORAGE_CONNECTION", want: "OTHER"},
		"pattern in the middle of a name":  {waitType: "PWAIT_SLEEP_X", want: "OTHER"},
		"unknown":                          {waitType: "SOMETHING_NEW", want: "OTHER"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, Of(test.waitType))
		})
	}
}
