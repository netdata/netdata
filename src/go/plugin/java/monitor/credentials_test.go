// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCredentials(t *testing.T) {
	uid, gid, err := parseCredentials("Uid:\t1001\t1001\t1001\t1001\nGid:\t1002\t1002\t1002\t1002\n")
	require.NoError(t, err)
	require.EqualValues(t, 1001, uid)
	require.EqualValues(t, 1002, gid)
	for _, status := range []string{"Uid: 0 1001 0 1001\nGid: 1 1 1 1", "Uid: 1 1 1 1", "Uid: 1 1 1 1\nGid: 1 2 1 1"} {
		_, _, err = parseCredentials(status)
		require.Error(t, err)
	}
}
