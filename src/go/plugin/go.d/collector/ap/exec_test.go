// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnprivilegedIW_Commands(t *testing.T) {
	// nd-run receives the iw path and the iw arguments.
	useFakeNDRun(t, `printf '%s|' "$@"`)
	iw := &unprivilegedIW{
		binPath: "/usr/sbin/iw",
		timeout: 5 * time.Second,
	}

	output, err := iw.listInterfaces(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/usr/sbin/iw|dev|", string(output))

	output, err = iw.stationDump(t.Context(), "wlan0")
	require.NoError(t, err)
	assert.Equal(t, "/usr/sbin/iw|wlan0|station|dump|", string(output))
}

func useFakeNDRun(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nd-run")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	t.Cleanup(ndexec.SetRunnerPathsForTests(path, ""))
}
