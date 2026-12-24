// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func TestUnprivilegedZpool_Commands(t *testing.T) {
	// nd-run receives the zpool path and the zpool arguments.
	ndRun := filepath.Join(t.TempDir(), "nd-run")
	require.NoError(t, os.WriteFile(ndRun, []byte("#!/bin/sh\nprintf '%s|' \"$@\"\n"), 0o755))
	t.Cleanup(ndexec.SetRunnerPathsForTests(ndRun, ""))
	zpool := &unprivilegedZpool{
		binPath: "/usr/sbin/zpool",
		timeout: 5 * time.Second,
	}

	output, err := zpool.listPools(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/usr/sbin/zpool|list|-p|", string(output))

	output, err = zpool.listVdevs(t.Context(), "my pool")
	require.NoError(t, err)
	assert.Equal(t, "/usr/sbin/zpool|list|-p|-v|-L|my pool|", string(output))
}
