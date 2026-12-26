// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollector_BackupChurnAndContextLimit(t *testing.T) {
	poll := backupSamples(t, 0)
	for i := range 64 {
		name := fmt.Sprintf("db%d", i)
		db := []string{name}
		got := poll(backupPoll{online: db, measured: db})
		require.Len(t, got, min(i+1, 3))
		require.Equal(t, fullAge, got[name])
	}
	// A gap consumes the same context budget as a reading until the old row retires.
	limited := backupSamples(t, 1)
	app, peer := []string{"app"}, []string{"peer"}
	require.Equal(t, map[string]string{"app": fullAge}, limited(backupPoll{online: app, measured: app}))
	next := backupPoll{online: []string{"app", "peer"}, measured: peer}
	require.Empty(t, limited(next))
	require.Empty(t, limited(next))
	require.Equal(t, map[string]string{"peer": fullAge}, limited(next))
}
