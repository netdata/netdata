// SPDX-License-Identifier: GPL-3.0-or-later

package procfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseStatus(t *testing.T) {
	tests := map[string]struct {
		status  string
		want    Status
		wantErr string
	}{
		"single identity": {
			status: "Name:\tjava\nUid:\t1001\t1001\t1001\t1001\nGid:\t1002\t1002\t1002\t1002\nNSpid:\t42\n",
			want: Status{
				UID:           1001,
				GID:           1002,
				PIDNamespaces: 1,
			},
		},
		"nested PID namespace": {
			status: "Uid: 1 1 1 1\nGid: 1 1 1 1\nNSpid:\t42\t1\n",
			want: Status{
				UID:           1,
				GID:           1,
				PIDNamespaces: 2,
			},
		},
		"mixed user": {
			status: "Uid: 0 1001 0 1001\nGid: 1 1 1 1",
			want: Status{
				UID:   1001,
				GID:   1,
				Mixed: true,
			},
		},
		"mixed group": {
			status: "Uid: 1 1 1 1\nGid: 1 2 1 1",
			want: Status{
				UID:   1,
				GID:   2,
				Mixed: true,
			},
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
			got, err := parseStatus(test.status)
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.wantErr)
			}
			require.Equal(t, test.want, got)
		})
	}
}

func TestReadStatusIsBounded(t *testing.T) {
	dir := t.TempDir()
	write := func(groups int) {
		status := "Uid: 1 1 1 1\nGid: 1 1 1 1\nGroups:\t" + strings.Repeat("4294967294 ", groups) + "\nNSpid:\t42\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600))
	}
	write(5000)
	got, err := ReadStatus(dir)
	require.NoError(t, err)
	require.Equal(t, Status{UID: 1, GID: 1, PIDNamespaces: 1}, got)

	write(65536)
	_, err = ReadStatus(dir)
	require.ErrorIs(t, err, ErrTooLarge)
}
