// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"github.com/stretchr/testify/require"
)

func policyFile(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires a root-owned policy in an isolated Linux test environment")
	}
	dir := t.TempDir()
	original := buildinfo.UserConfigDir
	buildinfo.UserConfigDir = dir
	t.Cleanup(func() { buildinfo.UserConfigDir = original })
	return filepath.Join(dir, "java-activation.conf")
}

func TestCollectNoticesBriefExclusion(t *testing.T) {
	policy := policyFile(t)
	require.NoError(t, os.WriteFile(policy, []byte("activation: live\nexclude_uids: [1001]\n"), 0644))
	c := New(RuntimeConfig{})
	p := protocol.Process{Application: "fixture", BootID: "boot", PID: 42, UID: 1001, StartTime: 10}
	c.setTarget(targetState{Process: p, Status: protocol.Attached})
	c.admit(attempt{Process: p, Status: protocol.Attached, Token: strings.Repeat("a", 64)})
	require.Len(t, c.credentials, 1)
	store, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cycle.CommitCycleSuccess())
	// No concurrent discovery or guard tick observed this short exclusion.
	require.NoError(t, os.WriteFile(policy, []byte("activation: live\n"), 0644))
	require.Empty(t, c.credentials)
	require.Empty(t, c.ingress.Snapshot(c.now(), sourceMaxAge))
}

func TestPolicyRecheckedAtDispatchAndExport(t *testing.T) {
	path := policyFile(t)
	setPolicy := func(value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(value), 0644))
	}
	const live = "activation: live\n"
	const excluded = live + "exclude_uids: [10001]\n"
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	c := New(runtime)
	j, err := openJournal(runtime.StateDir, p.BootID)
	require.NoError(t, err)
	defer j.close()
	setPolicy(live)
	policy, err := c.policy()
	require.NoError(t, err)
	pending, err := c.reconcile(j, h.processes, policy, "")
	require.NoError(t, err)
	require.Len(t, pending, 1)

	setPolicy(excluded)
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.Nil(t, req)
	require.Empty(t, j.state.Attempts)
	setPolicy("activation: off\n")
	req, err = c.dispatch(t.Context(), j, pending)
	require.ErrorIs(t, err, ErrDisabled)
	require.Nil(t, req)

	setPolicy(live)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Attached}))
	export := func() int {
		w := httptest.NewRecorder()
		c.receiver()(w, fixtureExport(t, p, req.Token))
		return w.Code
	}
	require.Equal(t, http.StatusOK, export())
	setPolicy(excluded)
	require.Equal(t, http.StatusUnauthorized, export())
	row := c.Applications()[0]
	require.Equal(t, "Excluded", row.Status)
	require.True(t, row.Restart)

	setPolicy(live)
	pending, err = c.reconcile(j, h.processes, policy, "")
	require.NoError(t, err)
	require.Empty(t, pending)
	require.Equal(t, http.StatusOK, export())
}
