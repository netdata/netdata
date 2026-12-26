// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseCredentials(t *testing.T) {
	tests := map[string]struct {
		status  string
		uid     uint32
		gid     uint32
		wantErr string
	}{
		"single identity": {
			status: "Name:\tjava\nUid:\t1001\t1001\t1001\t1001\nGid:\t1002\t1002\t1002\t1002\n",
			uid:    1001,
			gid:    1002,
		},
		"mixed user": {
			status:  "Uid: 0 1001 0 1001\nGid: 1 1 1 1",
			uid:     1001,
			gid:     1,
			wantErr: errMixedCredentials.Error(),
		},
		"mixed group": {
			status:  "Uid: 1 1 1 1\nGid: 1 2 1 1",
			uid:     1,
			gid:     2,
			wantErr: errMixedCredentials.Error(),
		},
		"missing group": {
			status:  "Uid: 1 1 1 1",
			wantErr: "missing credentials",
		},
		"missing filesystem ID": {
			status:  "Uid: 1 1 1\nGid: 1 1 1 1",
			wantErr: "invalid credentials",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			uid, gid, err := parseCredentials(test.status)
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.wantErr)
			}
			require.Equal(t, [2]uint32{test.uid, test.gid}, [2]uint32{uid, gid})
		})
	}
}
