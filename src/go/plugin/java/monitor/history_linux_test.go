// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
)

func TestCheckUnloaded(t *testing.T) {
	req := testRequest()
	r, dir := newTarget(t), t.TempDir()
	require.NoError(t, checkUnloaded(r.Dir, dir, req.ID()))

	r.StartAgent(req.PID)
	require.ErrorIs(t, checkUnloaded(r.Dir, dir, req.ID()), errPriorLoad, "the agent runs without a marker")

	r = newTarget(t)
	require.NoError(t, marker.Create(dir, req.ID()))
	require.ErrorIs(t, checkUnloaded(r.Dir, dir, req.ID()), errPriorLoad, "a load was started")

	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	require.ErrorIs(t, checkUnloaded(r.Dir, file, req.ID()), errPriorLoad, "the marker cannot be verified")
}

func TestPrepareHistory(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("the marker directory must belong to root")
	}
	// Every parent must be trusted, which rules out a temporary directory.
	parent, err := os.MkdirTemp("/run", "netdata-java-test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	dir := filepath.Join(parent, "history")
	require.NoError(t, os.Chmod(parent, 0755))
	req := testRequest()
	r := newTarget(t)

	require.NoError(t, prepareHistory(r.Dir, dir))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0755), info.Mode().Perm())

	exited := req.ID()
	exited.StartTime++
	require.NoError(t, marker.Create(dir, req.ID()))
	require.NoError(t, marker.Create(dir, exited))
	require.NoError(t, prepareHistory(r.Dir, dir))
	for id, want := range map[string]bool{req.ID().String(): true, exited.String(): false} {
		living, err := marker.Living(r.Dir, dir)
		require.NoError(t, err)
		require.Equal(t, want, len(living) == 1 && living[0].String() == id)
	}

	// An earlier version kept the directory private.
	require.NoError(t, os.Chmod(dir, 0700))
	require.EqualError(t, prepareHistory(r.Dir, dir), "The Netdata account cannot read the load history in "+dir+
		". Give this directory the mode 0755, then restart the job.")
	require.NoError(t, os.Chmod(dir, 0777))
	require.EqualError(t, prepareHistory(r.Dir, dir), "Cannot verify same-boot load history"+tryAgain)
}
