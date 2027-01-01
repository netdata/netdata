// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	namedID  = "go.d:collector:sample:pair"
	singleID = "go.d:collector:sample_pair"
)

type identityFixture struct {
	*gateHarness
	index         *discovery.InventoryIndex
	state         *continuationCollectorState
	named, single *confgroup.Group
}

// Drive the real discovery index synchronously. Apply waits for the lane
// transaction, so an absent binding can be checked without a sleep.
func newIdentityFixture(t *testing.T, auto bool) *identityFixture {
	t.Helper()
	h := &gateHarness{
		t:          t,
		output:     newProcessSynchronizedBuffer(),
		diagnostic: &recordingCompositionDiagnosticObserver{},
	}
	frames, err := lifecycle.NewFrameOwner(h.output)
	require.NoError(t, err)
	state := &continuationCollectorState{check: func(_ context.Context, option string) error {
		if option == "named" {
			return errors.New("named endpoint unavailable")
		}
		return nil
	}}
	named := collectorapi.Creator{
		JobConfigSchema: collectorapi.MockConfigSchema,
		Config:          func() any { return &collectorapi.MockConfiguration{} },
		Create:          func() collectorapi.CollectorV1 { return &continuationV1Collector{state: state} },
	}
	single := named
	single.InstancePolicy = collectorapi.InstancePolicySingle
	uids := lifecycle.NewUIDLedger()
	h.generation, err = newTestRunGeneration(t, runGenerationConfig{
		Generation:      1,
		ShutdownTimeout: time.Second,
		UIDs:            uids,
		Frames:          frames,
		Modules:         collectorapi.Registry{"sample": named, "sample_pair": single, "sample_pair_extra": named},
		Jobs:            testRunJobServices(t),
		Diagnostics:     h.diagnostic,
		Discovery:       runDiscoveryServices{Disabled: true, AutoEnable: auto},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		h.generation.Stop()
		require.NoError(t, h.generation.Wait(context.Background()))
		require.NoError(t, h.generation.run.FinishShutdown())
		closeRunTestUIDs(t, uids)
	})
	require.NoError(t, h.generation.start(context.Background()))
	index, err := h.generation.newJobInventory()
	require.NoError(t, err)
	group := func(module, name, option string) *confgroup.Group {
		config := confgroup.Config{
			"module": module, "name": name, "option_str": option, "update_every": 60, "autodetection_retry": 60,
		}.SetSourceType(confgroup.TypeUser).SetProvider("test").SetSource(option)
		return &confgroup.Group{Source: option, Configs: []confgroup.Config{config}}
	}
	return &identityFixture{
		gateHarness: h,
		index:       index,
		state:       state,
		named:       group("sample", "pair", "named"),
		single:      group("sample_pair", "sample_pair", "single"),
	}
}

func (f *identityFixture) observe(groups ...*confgroup.Group) {
	f.t.Helper()
	require.NoError(f.t, f.index.Apply(f.t.Context(), groups))
}

func (f *identityFixture) registration(t *testing.T, id, role string) string {
	t.Helper()
	echo := candidateEchoFixture{output: &candidateEchoOutput{processSynchronizedBuffer: f.output}}
	return echo.registration(t, id, role, 1)
}

func (f *identityFixture) requireConflict() {
	f.t.Helper()
	for _, event := range f.diagnostic.snapshot() {
		if event.Name == "collector output name conflict" && event.Resource == "sample_pair" {
			description := event.State + " " + event.Err.Error()
			require.Contains(f.t, description, namedID)
			require.Contains(f.t, description, singleID)
			return
		}
	}
	f.t.Fatal("no collector output name conflict reported")
}

func TestJobIdentityBatchConflict(t *testing.T) {
	for name, namedFirst := range map[string]bool{"named first": true, "single first": false} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t, true)
			first, second := f.named, f.single
			if !namedFirst {
				first, second = second, first
			}
			f.observe(first, second)
			f.requireConflict()
			for _, id := range []string{namedID, singleID} {
				require.NotContains(t, f.output.String(), "CONFIG "+id+" create")
				require.Equal(t, 404, f.command([]string{id, "get"}, ""))
			}
			require.Equal(t, 400, f.command([]string{"go.d:collector:sample", "add", "pair"}, "{}"))
			require.Zero(t, f.state.inits.Load())

			f.observe(&confgroup.Group{Source: f.single.Source})
			f.output.waitContains(t, "CONFIG "+namedID+" create failed")
			require.Equal(t, []string{"named"}, f.state.checked())
		})
	}
}

func TestJobIdentityIncumbentAndWithdrawal(t *testing.T) {
	for name, namedFirst := range map[string]bool{"failed named": true, "disabled single": false} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t, false)
			first, second, owner, other := f.named, f.single, namedID, singleID
			if !namedFirst {
				first, second, owner, other = second, first, singleID, namedID
			}
			f.observe(first)
			f.output.waitContains(t, "CONFIG "+owner+" create accepted")
			if !namedFirst {
				require.Equal(t, 200, f.command([]string{owner, "disable"}, ""))
			}
			f.observe(second)
			f.requireConflict()
			if namedFirst {
				require.Equal(t, 202, f.command([]string{owner, "enable"}, ""))
				f.output.waitContains(t, "CONFIG "+owner+" status failed")
				require.Equal(t, []string{"named"}, f.state.checked())
			} else {
				require.Equal(t, 400, f.command([]string{"go.d:collector:sample", "add", "pair"}, "{}"))
				require.Zero(t, f.state.inits.Load())
			}
			for _, command := range []string{"get", "enable", "disable", "restart", "remove"} {
				require.Equal(t, 404, f.command([]string{other, command}, ""), command)
			}
			require.Equal(t, 404, f.command([]string{other, "update"}, `{"option_str":"unexpected"}`))
			code, body := f.reply([]string{owner, "get"}, "")
			require.Equal(t, 200, code)
			require.Contains(t, body, first.Source)
			require.NotContains(t, f.output.String(), "CONFIG "+other+" create")

			f.observe(&confgroup.Group{Source: first.Source})
			f.output.waitContains(t, "CONFIG "+other+" create accepted")
			_, tail, deleted := strings.Cut(f.output.String(), "CONFIG "+owner+" delete")
			require.True(t, deleted)
			require.Contains(t, tail, "CONFIG "+other+" create accepted")
			require.Equal(t, 404, f.command([]string{owner, "enable"}, ""))
			require.Equal(t, 200, f.command([]string{other, "disable"}, ""))
			f.observe(first)
			require.Equal(t, 404, f.command([]string{owner, "get"}, ""))
			require.Equal(t, 200, f.command([]string{other, "get"}, ""))
			if namedFirst {
				require.Equal(t, []string{"named"}, f.state.checked())
			} else {
				require.Zero(t, f.state.inits.Load())
			}
		})
	}
}

func TestJobIdentityRemoveDynamicOwner(t *testing.T) {
	f := newIdentityFixture(t, false)
	add := []string{"go.d:collector:sample", "add", "pair"}
	require.Equal(t, 202, f.command(add, `{"option_str":"dynamic"}`))
	require.Equal(t, 200, f.command([]string{namedID, "disable"}, ""))
	f.observe(f.single)
	f.requireConflict()
	require.Equal(t, 200, f.command([]string{namedID, "remove"}, ""))
	f.output.waitContains(t, "CONFIG "+singleID+" create accepted")
	require.Equal(t, 400, f.command(add, "{}"))
	require.Equal(t, 200, f.command([]string{singleID, "disable"}, ""))
	f.observe(&confgroup.Group{Source: f.single.Source})
	require.Equal(t, 202, f.command(add, `{"option_str":"new"}`))
	code, body := f.reply([]string{namedID, "get"}, "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "new")
	require.Zero(t, f.state.inits.Load())
}

func TestJobIdentityRestoredOwner(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct {
		selection, payload string
		code               int
	}{
		"disabled override":           {selection: "saved", payload: savedPayload, code: 298},
		"blocked without graph entry": {selection: "blocked", code: 422},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t, false)
			template := "go.d:collector:sample"
			parent := f.registration(t, template, "template")
			decision := []string{template, "restore", parent, "1", "disabled", tc.selection, "pair"}
			require.Equal(t, tc.code, f.command(decision, tc.payload))
			child := f.registration(t, namedID, "publish")
			f.observe(f.single)
			f.requireConflict()
			require.NotContains(t, f.output.String(), "CONFIG "+singleID+" create")
			require.Equal(t, 404, f.command([]string{singleID, "get"}, ""))
			require.Equal(t, 200, f.command([]string{namedID, "remove", "restore-v1", child, "2"}, ""))
			generation := f.registration(t, singleID, "request")
			require.Equal(t, 404, f.command(decision, tc.payload), "a stale child must not change the new owner")
			require.Equal(t, 298, f.command([]string{singleID, "restore", generation, "3", "disabled", "file"}, ""))
			code, body := f.reply([]string{singleID, "get"}, "")
			require.Equal(t, 200, code)
			require.Contains(t, body, "single")
			f.observe(&confgroup.Group{Source: f.single.Source})
			require.Equal(t, 503, f.command(decision, tc.payload), "a retired template delivery cannot recreate the child")
			require.Zero(t, f.state.inits.Load())
		})
	}
}

func TestJobIdentityNoncanonicalSingleCannotReserveOutput(t *testing.T) {
	f := newIdentityFixture(t, false)
	named := f.named.Configs[0].SetName("pair_other")
	invalid := f.single.Configs[0].SetName("other")
	require.Equal(t, named.FullName(), invalid.FullName())
	f.observe(f.single, f.named)
	code, body := f.reply([]string{"go.d:collector:sample:pair_other", "get"}, "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "named")
	require.Zero(t, f.state.inits.Load())
}

func TestJobIdentitySavedContenderHandoff(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct {
		file, together, savedFirst, withdrawFile bool
	}{
		"saved only":                        {savedFirst: true},
		"saved only after incumbent policy": {savedFirst: false},
		"file before saved":                 {file: true},
		"saved before file":                 {file: true, savedFirst: true},
		"file withdrawn during conflict":    {file: true, savedFirst: true, withdrawFile: true},
		"no incumbent":                      {file: true, together: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t, false)
			template := "go.d:collector:sample"
			parent := f.registration(t, template, "template")
			decision := []string{template, "restore", parent, "1", "enabled", "saved", "pair"}
			if tc.together {
				f.observe(f.single, f.named)
			} else {
				f.observe(f.single)
				if tc.file && !tc.savedFirst {
					f.observe(f.named)
				}
			}
			disable := func() {
				t.Helper()
				gen := f.registration(t, singleID, "request")
				require.Equal(t, 298, f.command([]string{singleID, "restore", gen, "2", "disabled", "file"}, ""))
			}
			if !tc.together && !tc.savedFirst {
				disable()
			}
			require.Equal(t, 409, f.command(decision, savedPayload))
			if tc.savedFirst {
				disable()
				if tc.file {
					f.observe(f.named)
				}
			}
			if tc.withdrawFile {
				f.observe(&confgroup.Group{Source: f.named.Source})
			}
			require.NotContains(t, f.output.String(), "CONFIG "+namedID+" restore-v1 ")
			f.observe(&confgroup.Group{Source: f.single.Source})
			frame := "CONFIG " + namedID + " restore-v1 " + parent + " 1\n"
			require.Contains(t, f.output.String(), frame)
			require.NotContains(t, f.output.String(), "CONFIG "+namedID+" create")
			require.Equal(t, 503, f.command(decision, savedPayload))
			require.Equal(t, 503, f.command([]string{template, "add", "pair", "restore-v1", parent, "3"}, savedPayload))
			f.observe(f.named)
			f.observe(&confgroup.Group{Source: f.named.Source})
			require.Equal(t, 1, strings.Count(f.output.String(), frame))
			require.Zero(t, f.state.inits.Load())
			decision[3] = "3"
			require.Equal(t, 202, f.command(decision, `{"option_str":"fresh"}`))
			f.output.waitContains(t, "CONFIG "+namedID+" status running")
			require.Equal(t, []string{"fresh"}, f.state.checked())
		})
	}
}

func TestJobIdentitySavedContenderRevision(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	const (
		a       = "go.d:collector:sample"
		b       = "go.d:collector:sample_pair_extra"
		owner   = a + ":pair_extra_job"
		waiting = b + ":job"
	)
	f := newIdentityFixture(t, false)
	first := f.registration(t, a, "template")
	second := f.registration(t, b, "template")
	require.Equal(t, 298, f.command([]string{a, "restore", first, "2", "disabled", "saved", "pair_extra_job"}, savedPayload))
	child := f.registration(t, owner, "publish")
	for _, delivery := range []struct {
		generation, revision string
		code                 int
	}{
		{second, "1", 409}, {second, "3", 409}, {second, "1", 404}, {first, "99", 404},
	} {
		require.Equal(t, delivery.code, f.command([]string{b, "restore", delivery.generation, delivery.revision, "disabled", "blocked", "job"}, ""))
	}
	require.NotContains(t, f.output.String(), "CONFIG "+waiting+" ")
	require.Equal(t, 200, f.command([]string{owner, "remove", "restore-v1", child, "4"}, ""))
	frame := "CONFIG " + waiting + " restore-v1 " + second + " 3\n"
	f.output.waitContains(t, frame)
	_, tail, deleted := strings.Cut(f.output.String(), "CONFIG "+owner+" delete")
	require.True(t, deleted)
	require.Contains(t, tail, frame)
	require.Equal(t, 1, strings.Count(f.output.String(), "CONFIG "+waiting+" restore-v1 "))
	require.Equal(t, 503, f.command([]string{b, "restore", second, "3", "disabled", "blocked", "job"}, ""))
	require.Equal(t, 422, f.command([]string{b, "restore", second, "5", "disabled", "blocked", "job"}, ""))
	next := f.registration(t, waiting, "publish")
	require.Equal(t, 404, f.command([]string{a, "restore", first, "4", "enabled", "saved", "pair_extra_job"}, savedPayload))
	require.Equal(t, 200, f.command([]string{waiting, "remove", "restore-v1", next, "6"}, ""))
	require.Equal(t, 503, f.command([]string{a, "restore", first, "4", "enabled", "saved", "pair_extra_job"}, savedPayload))
	require.NotContains(t, f.output.String(), "CONFIG "+owner+" restore-v1 ")
	require.Zero(t, f.state.inits.Load())
}

func TestJobIdentityRemoveSavedContender(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	f := newIdentityFixture(t, false)
	template := "go.d:collector:sample"
	parent := f.registration(t, template, "template")
	f.observe(f.single)
	owner := f.registration(t, singleID, "request")
	require.Equal(t, 202, f.command([]string{singleID, "restore", owner, "1", "enabled", "file"}, ""))
	f.output.waitContains(t, "CONFIG "+singleID+" status running")

	f.observe(f.named)
	remove := func(generation, revision string) int {
		return f.command([]string{namedID, "remove", "restore-v1", generation, revision}, "")
	}
	require.Equal(t, 404, remove("s2", "3"), "a file alone cannot be removed")
	decision := []string{template, "restore", parent, "2", "enabled", "saved", "pair"}
	assert.Equal(t, 409, f.command(decision, savedPayload))
	assert.Equal(t, 409, f.command(decision, savedPayload), "a lost reply can be retried")
	require.Equal(t, 404, f.command([]string{namedID, "get"}, ""))
	require.Equal(t, 404, f.command([]string{namedID, "disable", "restore-v1", "s2", "3"}, ""))
	require.Equal(t, 404, remove(owner, "3"))
	require.Equal(t, 404, remove("s2", "2"))
	require.Equal(t, 200, remove("s2", "3"))
	require.Equal(t, 404, remove("s2", "4"))
	decision[3] = "3"
	require.Equal(t, 404, f.command(decision, savedPayload), "the removal fences older template decisions")
	code, body := f.reply([]string{singleID, "get", "restore-v1", owner, "4"}, "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "single")
	require.Equal(t, []string{"single"}, f.state.checked())
	require.NotContains(t, f.output.String(), "CONFIG "+singleID+" delete")
	require.NotContains(t, f.output.String(), "CONFIG "+namedID+" ")

	// Removing the override must preserve the competitor's own file.
	f.observe(&confgroup.Group{Source: f.single.Source})
	gen := f.registration(t, namedID, "request")
	require.Equal(t, 298, f.command([]string{namedID, "restore", gen, "5", "disabled", "file"}, ""))
	code, body = f.reply([]string{namedID, "get"}, "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "named")
	require.NotContains(t, f.output.String(), "CONFIG "+namedID+" restore-v1 ")
}

func TestJobIdentityRemoveSavedLeavesFileOnly(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	f := newIdentityFixture(t, false)
	template := "go.d:collector:sample"
	parent := f.registration(t, template, "template")
	f.observe(f.single, f.named)
	decision := []string{template, "restore", parent, "1", "disabled", "saved", "pair"}
	assert.Equal(t, 409, f.command(decision, savedPayload))
	f.observe(&confgroup.Group{Source: f.named.Source})
	require.Equal(t, 200, f.command([]string{namedID, "remove", "restore-v1", "s1", "2"}, ""))
	gen := f.registration(t, singleID, "request")
	require.Zero(t, f.state.inits.Load())
	require.Equal(t, 298, f.command([]string{singleID, "restore", gen, "3", "disabled", "file"}, ""))
	require.NotContains(t, f.output.String(), "CONFIG "+namedID+" ")
}

func TestJobIdentityRemoveOneOfTwoSaved(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for _, policy := range []string{"enabled", "disabled"} {
		for _, first := range []int{0, 1} {
			for _, remove := range []int{0, 1} {
				for _, withdraw := range []string{"together", "first", "second"} {
					name := fmt.Sprintf("%s/restore%d/remove%d/withdraw-%s", policy, first, remove, withdraw)
					t.Run(name, func(t *testing.T) {
						testRemoveOneOfTwoSaved(t, policy, first, remove, withdraw)
					})
				}
			}
		}
	}
}

func testRemoveOneOfTwoSaved(t *testing.T, policy string, first, remove int, withdraw string) {
	f := newIdentityFixture(t, false)
	// Two named jobs, as in powerdns:recursor_main and powerdns_recursor:main.
	f.named.Configs[0].SetName("pair_extra_job")
	f.single.Configs[0].SetModule("sample_pair_extra").SetName("job")
	f.observe(f.named, f.single)
	type child struct {
		id, parent, revision string
		decision             []string
	}
	newChild := func(group *confgroup.Group) *child {
		cfg := group.Configs[0]
		template := "go.d:collector:" + cfg.Module()
		parent := f.registration(t, template, "template")
		return &child{
			id:       template + ":" + cfg.Name(),
			parent:   parent,
			decision: []string{template, "restore", parent, "", policy, "saved", cfg.Name()},
		}
	}
	jobs := []*child{newChild(f.named), newChild(f.single)}
	deliver := func(revision int) {
		t.Helper()
		for n, job := range []*child{jobs[first], jobs[1-first]} {
			job.revision = fmt.Sprint(revision + n)
			job.decision[3] = job.revision
			assert.Equal(t, 409, f.command(job.decision, savedPayload))
		}
	}
	deliver(1)
	a, b := &confgroup.Group{Source: f.named.Source}, &confgroup.Group{Source: f.single.Source}
	if withdraw == "together" {
		f.observe(a, b)
		deliver(3) // The Agent may have superseded both decisions.
	} else {
		if withdraw == "second" {
			a, b = b, a
		}
		f.observe(a)
		f.observe(b)
	}
	for _, job := range jobs {
		require.NotContains(t, f.output.String(), "CONFIG "+job.id+" ")
	}
	drop, keep := jobs[remove], jobs[1-remove]
	require.Equal(t, 404, f.command([]string{drop.id, "remove", "restore-v1", "s" + keep.revision, "5"}, ""))
	require.Equal(t, 200, f.command([]string{drop.id, "remove", "restore-v1", "s" + drop.revision, "5"}, ""))
	frame := "CONFIG " + keep.id + " restore-v1 " + keep.parent + " " + keep.revision + "\n"
	f.output.waitContains(t, frame)
	require.Equal(t, 404, f.command(drop.decision, savedPayload))
	require.Equal(t, 503, f.command(keep.decision, savedPayload))
	require.Zero(t, f.state.inits.Load())
	require.NotContains(t, f.output.String(), "CONFIG "+keep.id+" create")

	keep.decision[3] = "6"
	code := f.command(keep.decision, `{"option_str":"fresh"}`)
	if policy == "enabled" {
		require.Equal(t, 202, code)
		f.output.waitContains(t, "CONFIG "+keep.id+" status running")
		require.Equal(t, []string{"fresh"}, f.state.checked())
	} else {
		require.Equal(t, 298, code)
		require.Zero(t, f.state.inits.Load())
	}
	require.Equal(t, "s6", f.registration(t, keep.id, "publish"))
	code, body := f.reply([]string{keep.id, "get"}, "")
	require.Equal(t, 200, code)
	require.Contains(t, body, "fresh")
	require.Equal(t, 1, strings.Count(f.output.String(), "CONFIG "+keep.id+" restore-v1 "))
	require.NotContains(t, f.output.String(), "CONFIG "+drop.id+" ")
}
