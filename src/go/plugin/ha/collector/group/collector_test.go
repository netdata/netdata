// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMemberID = "11111111-1111-4111-8111-111111111111"

// testProcess is one simulated plugin process: what its group jobs borrow and the registries they share.
type testProcess struct {
	Dependencies
	proc *process
}

// newTestProcess returns a process of the member with the given ID and host name, with its own state directory.
func newTestProcess(t *testing.T, id, name string) testProcess {
	t.Helper()
	return testProcess{
		Dependencies: Dependencies{
			Registry: status.NewRegistry(),
			StateDir: filepath.Join(t.TempDir(), "ha"),
			Member: status.Identity{
				ID:   id,
				Name: name,
			},
			Ownership: ownersvc.New(ownersvc.Endpoint{}, nil),
		},
		proc: newProcess(),
	}
}

func testDeps(t *testing.T) testProcess {
	t.Helper()
	return newTestProcess(t, testMemberID, "poller-a")
}

func newGroup(deps testProcess, name string) *Collector {
	c := newCollector(deps.Dependencies, deps.proc)
	c.Name = name
	return c
}

func TestConfigurationSerialize(t *testing.T) {
	cfgJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	cfgYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, newCollector(Dependencies{}, nil), cfgJSON, cfgYAML)
}

func TestShippedArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, charts)
	healthConfig, err := os.ReadFile(filepath.Join("..", "..", "config", "health.d", "ha.conf"))
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, healthConfig, charts)
}

// Init and Check validate configuration only: they run on configuration tests and
// replacement candidates while the group's runtime is live, so they must not touch
// the state directory.
func TestInitCheck(t *testing.T) {
	tests := map[string]struct {
		name      string
		modify    func(*Dependencies)
		wantError bool
	}{
		// The grammar itself is tested with ownership.ValidateGroupName.
		"valid":        {name: "pollers"},
		"invalid name": {name: "Pollers", wantError: true},
		"no registry": {
			name:      "pollers",
			modify:    func(d *Dependencies) { d.Registry = nil },
			wantError: true,
		},
		"no state directory": {
			name:      "pollers",
			modify:    func(d *Dependencies) { d.StateDir = "" },
			wantError: true,
		},
		"no Agent unique ID": {
			name:      "pollers",
			modify:    func(d *Dependencies) { d.Member.ID = "" },
			wantError: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := testDeps(t)
			if test.modify != nil {
				test.modify(&deps.Dependencies)
			}
			c := newGroup(deps, test.name)
			err := c.Init(context.Background())
			if test.wantError {
				require.Error(t, err)
				assert.Equal(t, collectorapi.LifecycleErrorPermanent, collectorapi.ClassifyLifecycleError(err))
			} else {
				require.NoError(t, err)
				require.NoError(t, c.Check(context.Background()))
			}
			c.Cleanup(context.Background())
			if deps.StateDir != "" {
				_, err := os.Lstat(deps.StateDir)
				assert.ErrorIs(t, err, os.ErrNotExist, "Init and Check must not create the state directory")
			}
			if deps.Registry != nil {
				assert.Empty(t, deps.Registry.Groups())
			}
		})
	}
}

// runningGroup is a group runtime a test started: its collector, the cancel that stops Run and Run's result.
type runningGroup struct {
	collector *Collector
	cancel    context.CancelFunc
	done      chan error
}

// startGroup starts Run and waits for readiness or a startup failure.
func startGroup(t *testing.T, c *Collector) (*runningGroup, error) {
	t.Helper()
	require.NoError(t, c.Init(context.Background()))
	require.NoError(t, c.Check(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	r := &runningGroup{
		collector: c,
		cancel:    cancel,
		done:      make(chan error, 1),
	}
	ready := make(chan struct{})
	go func() { r.done <- c.Run(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
		t.Cleanup(func() { r.stop(t) })
		return r, nil
	case err := <-r.done:
		cancel()
		require.Error(t, err, "Run returned nil before readiness")
		return nil, err
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("group did not become ready")
		return nil, nil
	}
}

func (r *runningGroup) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case err, ok := <-r.done:
		if ok {
			require.NoError(t, err)
			close(r.done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

// A group without a listener has nobody to wait for: it takes the active role at
// every process start, with a higher epoch.
func TestRunTakesOverWithAHigherEpochOnEveryStart(t *testing.T) {
	deps := testDeps(t)
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	for wantEpoch := uint64(1); wantEpoch <= 3; wantEpoch++ {
		// A process start: no state is carried over from the previous runtime.
		deps.proc = newProcess()
		c := newGroup(deps, "pollers")
		c.now = func() time.Time { return since }
		r, err := startGroup(t, c)
		require.NoError(t, err)

		st, err := loadState(deps.StateDir, "pollers")
		require.NoError(t, err)
		assert.Equal(t, persistedState{
			TakeoverEpoch: wantEpoch,
		}, st, "the epoch is durable before readiness")
		assert.Equal(t, []status.Group{{
			Name: "pollers",
			Members: []status.MemberRow{{
				Identity:   deps.Member,
				Local:      true,
				Membership: status.MembershipAlive,
				Role:       status.RoleActive,
				Epoch:      wantEpoch,
				Since:      since,
				Status:     statusNoListener,
			}},
		}}, deps.Registry.Groups())

		r.stop(t)
		assert.Empty(t, deps.Registry.Groups(), "a stopped group is withdrawn")
		c.Cleanup(context.Background())
	}
}

// Groups side by side keep separate state files and separate rows.
func TestRunGroupsAreIndependent(t *testing.T) {
	deps := testDeps(t)
	_, err := startGroup(t, newGroup(deps, "a"))
	require.NoError(t, err)
	b, err := startGroup(t, newGroup(deps, "b"))
	require.NoError(t, err)
	b.stop(t)
	deps.proc = newProcess()
	_, err = startGroup(t, newGroup(deps, "b"))
	require.NoError(t, err)

	epochs := map[string]uint64{}
	for _, g := range deps.Registry.Groups() {
		require.Len(t, g.Members, 1)
		epochs[g.Name] = g.Members[0].Epoch
	}
	assert.Equal(t, map[string]uint64{"a": 1, "b": 2}, epochs)
}

// State that cannot be trusted fails startup before readiness and leaves the
// group unpublished; the Agent then reports the job as failed.
func TestRunRefusesUntrustedState(t *testing.T) {
	tests := map[string]struct {
		prepare func(t *testing.T, stateDir, outside string)
	}{
		"state file is a symbolic link": {
			prepare: func(t *testing.T, stateDir, outside string) {
				require.NoError(t, os.MkdirAll(stateDir, 0o750))
				target := filepath.Join(outside, "elsewhere.json")
				require.NoError(t, os.WriteFile(target, []byte(`{"takeover_epoch":7}`), 0o640))
				require.NoError(t, os.Symlink(target, statePath(stateDir, "pollers")))
			},
		},
		"state directory is a symbolic link": {
			prepare: func(t *testing.T, stateDir, outside string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(stateDir), 0o750))
				require.NoError(t, os.Symlink(outside, stateDir))
			},
		},
	}
	// Content the plugin never writes: accepting it could lower the epoch or drop a hold.
	for name, content := range map[string]string{
		"truncated":       `{`,
		"null":            `null`,
		"empty object":    `{}`,
		"no newline":      `{"takeover_epoch":0}`,
		"hold not set":    "{\"takeover_epoch\":5,\"forced_standby\":false}\n",
		"key order":       "{\"forced_standby\":true,\"takeover_epoch\":5}\n",
		"hold as string":  "{\"takeover_epoch\":5,\"forced_standby\":\"true\"}\n",
		"negative epoch":  `{"takeover_epoch":-1}`,
		"unknown field":   `{"takeover_epoch":5,"epoch":9}`,
		"trailing data":   `{"takeover_epoch":5} {"takeover_epoch":1}`,
		"trailing brace":  `{"takeover_epoch":5}}`,
		"duplicate key":   `{"takeover_epoch":9,"takeover_epoch":1}`,
		"key case":        `{"Takeover_Epoch":3}`,
		"foreign content": `{"epoch":9}`,
	} {
		tests["state file is damaged: "+name] = struct {
			prepare func(t *testing.T, stateDir, outside string)
		}{
			prepare: func(t *testing.T, stateDir, _ string) {
				require.NoError(t, os.MkdirAll(stateDir, 0o750))
				require.NoError(t, os.WriteFile(statePath(stateDir, "pollers"), []byte(content), 0o640))
			},
		}
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := testDeps(t)
			outside := t.TempDir()
			test.prepare(t, deps.StateDir, outside)
			before := snapshotDir(t, outside)

			_, err := startGroup(t, newGroup(deps, "pollers"))
			require.Error(t, err)
			assert.Empty(t, deps.Registry.Groups())
			assert.Equal(t, before, snapshotDir(t, outside), "nothing is written through the link")
		})
	}
}

func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	files := map[string]string{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		files[e.Name()] = string(data)
	}
	return files
}

func TestRunReturnsOnCancellationBeforeStart(t *testing.T) {
	deps := testDeps(t)
	c := newGroup(deps, "pollers")
	require.NoError(t, c.Init(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.Run(ctx, func() { t.Error("ready after cancellation") })
	require.ErrorIs(t, err, context.Canceled)
	_, err = os.Lstat(deps.StateDir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCollect(t *testing.T) {
	deps := testDeps(t)
	c := newGroup(deps, "pollers")

	_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.Error(t, err, "no samples before the runtime holds a role")

	r, err := startGroup(t, c)
	require.NoError(t, err)
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]metrix.SampleValue{
		`role_state{role_state="active"}`:         1,
		`role_state{role_state="pending"}`:        0,
		`role_state{role_state="standby"}`:        0,
		`role_state{role_state="forced_standby"}`: 0,
		"takeover_epoch":                          1,
		"members_alive":                           1,
		"members_failed":                          0,
		"members_left":                            0,
		"active_members":                          1,
		"units_owned_here":                        0,
		"units_owned_elsewhere":                   0,
		"units_no_owner":                          0,
		"units_no_owner_overdue":                  0,
		"units_single_candidate":                  0,
		"units_shared_node":                       0,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// A collection admitted just before a stop can run after Run has returned.
	r.stop(t)
	_, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.Error(t, err, "no samples once the runtime has given up its role")
}

// A runtime that replaces the previous one within the carry-over lifetime keeps
// its role, epoch and the time it took the role; after it, a group without a
// listener takes over again.
func TestRunCarriesOverTheRole(t *testing.T) {
	deps := testDeps(t)
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	lifetime := defaultHoldDown / 2

	tests := []struct {
		after     time.Duration
		wantEpoch uint64
		wantSince time.Time
	}{
		{after: 0, wantEpoch: 1, wantSince: start},
		{after: lifetime - time.Millisecond, wantEpoch: 1, wantSince: start},
		{after: lifetime, wantEpoch: 2, wantSince: start.Add(2*lifetime - time.Millisecond)},
	}
	for _, test := range tests {
		now = now.Add(test.after)
		c := newGroup(deps, "pollers")
		c.now = clock
		r, err := startGroup(t, c)
		require.NoError(t, err)
		local, ok := c.latestReport()
		require.True(t, ok)
		assert.Equal(t, status.RoleActive, local.role, "after %v", test.after)
		assert.Equal(t, test.wantEpoch, local.epoch, "after %v", test.after)
		groups := deps.Registry.Groups()
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Members, 1)
		assert.Equal(t, test.wantSince, groups[0].Members[0].Since, "after %v", test.after)
		r.stop(t)
	}
}

func TestInitNetworkOptions(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	shortKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 16))
	tests := map[string]struct {
		modify    func(*Collector)
		otherHeld bool
		wantError bool
	}{
		"no network":     {modify: func(*Collector) {}},
		"listen and key": {modify: func(c *Collector) { c.Listen, c.Key = "127.0.0.1:7946", key }},
		"wildcard listen with peers and advertise": {modify: func(c *Collector) {
			c.Listen, c.Key, c.Advertise = "0.0.0.0:7946", key, "10.0.0.1:7946"
			c.Peers = []string{"10.0.0.2", "db.example:7000"}
		}},
		"listen without key":    {modify: func(c *Collector) { c.Listen = "127.0.0.1:7946" }, wantError: true},
		"key is not base64":     {modify: func(c *Collector) { c.Listen, c.Key = "127.0.0.1:7946", "not base64!" }, wantError: true},
		"key of 16 bytes":       {modify: func(c *Collector) { c.Listen, c.Key = "127.0.0.1:7946", shortKey }, wantError: true},
		"listen without port":   {modify: func(c *Collector) { c.Listen, c.Key = "127.0.0.1", key }, wantError: true},
		"listen with host name": {modify: func(c *Collector) { c.Listen, c.Key = "localhost:7946", key }, wantError: true},
		"peers without listen":  {modify: func(c *Collector) { c.Peers = []string{"10.0.0.2"} }, wantError: true},
		"advertise without listen": {
			modify:    func(c *Collector) { c.Advertise = "10.0.0.1:7946" },
			wantError: true,
		},
		"hold-down below the bound": {
			modify:    func(c *Collector) { c.HoldDown = confopt.Duration(time.Second) },
			wantError: true,
		},
		"hold-down above the bound": {
			modify:    func(c *Collector) { c.HoldDown = confopt.Duration(11 * time.Minute) },
			wantError: true,
		},
		"failure timeout below the bound": {
			modify:    func(c *Collector) { c.FailureTimeout = confopt.Duration(time.Second) },
			wantError: true,
		},
		"failure timeout above the bound": {
			modify:    func(c *Collector) { c.FailureTimeout = confopt.Duration(2 * time.Minute) },
			wantError: true,
		},
		"port held by another group": {
			modify:    func(c *Collector) { c.Listen, c.Key = "127.0.0.1:7946", key },
			otherHeld: true,
			wantError: true,
		},
		"port held by another group, spelled with a leading zero": {
			modify:    func(c *Collector) { c.Listen, c.Key = "127.0.0.1:07946", key },
			otherHeld: true,
			wantError: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := testDeps(t)
			if test.otherHeld {
				// Any address on the same port conflicts.
				require.NoError(t, deps.proc.listeners.Claim("10.0.0.9:7946", "other"))
			}
			c := newGroup(deps, "pollers")
			test.modify(c)
			err := c.Init(context.Background())
			if !test.wantError {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, collectorapi.LifecycleErrorPermanent, collectorapi.ClassifyLifecycleError(err))
			assert.NotContains(t, err.Error(), key)
			assert.NotContains(t, err.Error(), shortKey)
		})
	}
}
