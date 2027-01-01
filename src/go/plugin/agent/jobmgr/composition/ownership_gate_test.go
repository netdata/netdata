// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/require"
)

func gateReached(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the build did not reach the held call")
	}
}

func TestOwnershipGateStandbyGrantLoss(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	require.False(t, h.consumer.isCollecting(gateJobID))
	h.noMoreProbes(0, 0)

	h.consumer.grant(gateUnitID)
	h.running()
	h.noMoreProbes(1, 1)

	h.consumer.lose(gateUnitID)
	h.standby()
	require.False(t, h.consumer.isCollecting(gateJobID))
	h.noMoreProbes(1, 1)
	require.Zero(t, h.consumer.released(gateJobID), "the rebuild after a loss keeps the unit")
}

func TestOwnershipGateUnsharedJobIsInert(t *testing.T) {
	h := newGateHarness(t)
	require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1}`))
	require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
	h.waitGraph(dyncfg.StatusRunning)
	require.Zero(t, h.consumer.setCount(), "an unshared job registers nothing")
	require.Zero(t, h.check.reconciles.Load(), "an unshared job has no claim to reconcile")
	require.LessOrEqual(t, h.check.reads.Load(), int64(1), "an unshared job reads the gate once per run")
	_, registered := h.consumer.registered(gateJobID)
	require.False(t, registered)
	require.False(t, h.generation.dyncfg.NodeHeld(gateJobID), "an unshared job without a vnode holds no node")
	require.NotContains(t, h.statusFrames(), dyncfg.StatusStandby.String())
	h.noMoreProbes(1, 1)
}

func TestOwnershipGateLossDuringBuild(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	entered, release := h.probe.holdInit()
	h.consumer.grant(gateUnitID)
	gateReached(t, entered)
	h.consumer.lose(gateUnitID)
	mark := len(h.output.String())
	release()
	// The installing read sees the loss: the wait commit publishes standby
	// and the probed job is never installed.
	h.waitPublishedSince(mark, dyncfg.StatusStandby)
	require.NotContains(t, h.output.String()[mark:], "status running")
	require.Equal(t, dyncfg.StatusAccepted.String(), h.graphStatus())
	require.False(t, h.consumer.isCollecting(gateJobID))
	h.noMoreProbes(1, 1)
}

func TestOwnershipGateLossAfterDecidingRead(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	// The loss lands right after the read that decides installation said
	// collect: the check queued on the job's lane stops the installed job.
	fired := h.consumer.onceReadFrom("prepareControllerActivation", true, func(key string) {
		h.consumer.set(gateUnitID, false, ownership.StatusStandby)
		go h.gate.OnChange(key)
	})
	before := len(h.consumer.collectingReports(gateJobID))
	h.consumer.grant(gateUnitID)
	require.Eventually(t, fired, 5*time.Second, time.Millisecond, "the deciding read was not reached")
	// The job was installed and then stopped by the check, in that order.
	require.Eventually(t, func() bool {
		reports := h.consumer.collectingReports(gateJobID)[before:]
		installed := slices.Index(reports, true)
		return installed >= 0 && slices.Contains(reports[installed:], false) &&
			h.lastStatus() == dyncfg.StatusStandby.String()
	}, 5*time.Second, time.Millisecond, "reported %v, published %v",
		h.consumer.collectingReports(gateJobID), h.statusFrames())
	h.standby()
	h.noMoreProbes(1, 1)
}

func TestOwnershipGateGrantDuringBuild(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	// A changed option rebuilds the standby job; the grant lands right after
	// the build's advisory read said "not collect" and must not be lost.
	fired := h.consumer.onceReadFrom("preparedJobCandidate).run", false, func(key string) {
		h.consumer.set(gateUnitID, true, ownership.StatusOwned)
		go h.gate.OnChange(key)
	})
	submitted := h.submit(
		[]string{gateExternal, "update"},
		`{"update_every":1,"option_str":"changed","ha":{"name":"`+gateUnitName+`"}}`,
	)
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+submitted+" ")
	code, _ := h.result(submitted)
	require.Equal(t, 202, code)
	require.Eventually(t, fired, 5*time.Second, time.Millisecond, "the advisory read was not reached")
	h.running()
}

func TestOwnershipGateRestartFailedJobAfterLoss(t *testing.T) {
	h := newGateHarness(t)
	h.probe.failCheck.Store(true)
	h.addShared(`,"autodetection_retry":0`)
	h.consumer.grant(gateUnitID)
	h.waitGraph(dyncfg.StatusFailed)
	h.consumer.lose(gateUnitID)
	// The restart's preflight reaches the gate: the job waits in standby and
	// the restart is answered.
	code, body := h.reply([]string{gateExternal, "restart"}, "")
	require.Equal(t, 503, code)
	require.Contains(t, body, "standby")
	h.standby()
}

func TestOwnershipGateLossDuringUpdatePreflight(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	entered, release := h.probe.holdInit()
	submitted := h.submit(
		[]string{gateExternal, "update"},
		`{"update_every":1,"option_str":"changed","ha":{"name":"`+gateUnitName+`"}}`,
	)
	gateReached(t, entered)
	h.consumer.lose(gateUnitID)
	release()
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+submitted+" ")
	code, _ := h.result(submitted)
	require.Equal(t, 202, code)
	h.standby()
	require.False(t, h.consumer.isCollecting(gateJobID))
}

func TestOwnershipGateDisableDuringBuild(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	entered, release := h.probe.holdInit()
	h.consumer.grant(gateUnitID)
	gateReached(t, entered)
	submitted := h.submit([]string{gateExternal, "disable"}, "")
	release()
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+submitted+" ")
	h.waitGraph(dyncfg.StatusDisabled)
	h.waitPublished(dyncfg.StatusDisabled)
	require.Eventually(
		t,
		func() bool { _, ok := h.consumer.registered(gateJobID); return !ok },
		5*time.Second,
		time.Millisecond,
		"a disabled job releases its unit",
	)
	require.Never(
		t,
		func() bool { return h.graphStatus() == dyncfg.StatusRunning.String() },
		200*time.Millisecond,
		time.Millisecond,
	)
}

func TestOwnershipGateJobJoinsHeldUnit(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	// A second job of the same unit collects at once: Set answers collect
	// and no change follows for its key.
	require.Equal(
		t,
		202,
		h.command(
			[]string{"go.d:collector:test", "add", "other"},
			`{"update_every":1,"ha":{"name":"`+gateUnitName+`"}}`,
		),
	)
	require.Equal(t, 202, h.command([]string{"go.d:collector:test:other", "enable"}, ""))
	require.Eventually(t, func() bool {
		return strings.Contains(h.output.String(), "CONFIG go.d:collector:test:other status running")
	}, 5*time.Second, time.Millisecond)
	require.True(t, h.consumer.isCollecting("test_other"))
}

func TestOwnershipGateUncoordinatedDecisionsCollect(t *testing.T) {
	for name, answer := range map[string]ownership.Status{
		"unit past the no-answer grace": ownership.StatusNone,
		"invalid unit":                  ownership.StatusInvalidUnit,
		"no group":                      ownership.StatusNoGroup,
	} {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness(t)
			h.addShared("")
			h.standby()
			h.consumer.decide(gateUnitID, true, answer)
			h.running()
		})
	}
	t.Run("unit refused before registration", func(t *testing.T) {
		h := newGateHarness(t)
		// The consumer answers collect at Set: the waiting commit wakes the
		// job itself.
		h.consumer.decide(gateUnitID, true, ownership.StatusInvalidUnit)
		h.addShared("")
		h.running()
	})
}

func TestOwnershipGateMasterAloneNoProvider(t *testing.T) {
	// With no provider the consumer collects a unit NoAnswerGrace after it
	// was added and reports the change (pkg/ownership
	// TestConsumerWithoutProvider). The fake consumer makes that report here:
	// the job waits in standby until it and then runs.
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	h.noMoreProbes(0, 0)
	h.consumer.decide(gateUnitID, true, ownership.StatusNone)
	h.running()
	h.noMoreProbes(1, 1)
}

func TestOwnershipGateLossWhileFailed(t *testing.T) {
	h := newGateHarness(t)
	h.probe.failCheck.Store(true)
	h.addShared(`,"autodetection_retry":1`)
	h.consumer.grant(gateUnitID)
	h.waitGraph(dyncfg.StatusFailed)
	inits, checks := h.probe.inits.Load(), h.probe.checks.Load()
	h.consumer.lose(gateUnitID)
	// No runtime is installed, so the check stops nothing; the next retry
	// reads the decision and waits without Init or Check.
	h.tick(2)
	h.standby()
	h.noMoreProbes(inits, checks)
}

func TestOwnershipGateCommandTable(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()

	t.Run("enable an enabled standby job", func(t *testing.T) {
		uid := h.submit([]string{gateExternal, "enable"}, "")
		h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
		code, _ := h.result(uid)
		require.Equal(t, 202, code)
		require.Eventually(t, func() bool { return h.frameAfterResult(uid) != "" }, 5*time.Second, time.Millisecond)
		require.Equal(t, dyncfg.StatusStandby.String(), h.frameAfterResult(uid), "the reply precedes the status resend")
	})
	t.Run("restart a standby job", func(t *testing.T) {
		code, body := h.reply([]string{gateExternal, "restart"}, "")
		require.Equal(t, 405, code)
		require.Contains(t, body, "restarting is not allowed in 'standby' state.")
	})
	t.Run("update a standby job to another unit", func(t *testing.T) {
		before := h.consumer.setCount()
		uid := h.submit([]string{gateExternal, "update"}, `{"update_every":1,"ha":{"name":"unit-b"}}`)
		h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
		code, _ := h.result(uid)
		require.Equal(t, 202, code)
		require.Eventually(t, func() bool {
			u, ok := h.consumer.registered(gateJobID)
			return ok && u.ID == "manual:unit-b" && h.consumer.setCount() > before
		}, 5*time.Second, time.Millisecond)
		h.waitPublished(dyncfg.StatusStandby)
		h.noMoreProbes(0, 0)
	})
	t.Run("test a standby job", func(t *testing.T) {
		require.Equal(t, 200, h.command([]string{gateExternal, "test"}, `{"update_every":1,"ha":{"name":"unit-b"}}`))
		require.EqualValues(t, 1, h.probe.checks.Load())
		h.waitPublished(dyncfg.StatusStandby)
	})
	t.Run("remove a standby job", func(t *testing.T) {
		require.Equal(t, 200, h.command([]string{gateExternal, "remove"}, ""))
		require.Eventually(
			t,
			func() bool { _, ok := h.consumer.registered(gateJobID); return !ok },
			5*time.Second,
			time.Millisecond,
		)
	})
}

// A rejected change keeps a standby job waiting: every frame restates
// standby, including those of commands queued behind the rejection, and a
// later grant still starts the job.
func TestOwnershipGateRejectedUpdateRestatesStandby(t *testing.T) {
	tests := map[string]struct {
		queueEnable bool
	}{
		"rejected update":                    {},
		"enable queued behind the rejection": {queueEnable: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness(t)
			h.addShared("")
			h.standby()
			mark := len(h.statusFrames())

			uid := h.submit([]string{gateExternal, "update"},
				`{"update_every":1,"vnode":"missing","ha":{"name":"`+gateUnitName+`"}}`)
			last, frames := uid, 2 // the rejection's restatement and the wait's commit
			if tc.queueEnable {
				last, frames = h.submit([]string{gateExternal, "enable"}, ""), 3
			}
			h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+last+" ")
			code, body := h.result(uid)
			require.Equal(t, 503, code, body)
			require.Eventually(t, func() bool { return len(h.statusFrames())-mark >= frames }, 5*time.Second,
				time.Millisecond)
			require.Equal(t, slices.Repeat([]string{dyncfg.StatusStandby.String()}, frames), h.statusFrames()[mark:])

			h.consumer.grant(gateUnitID)
			h.running()
		})
	}
}

// A command answered while the rejection's resumed activation decides again
// restates standby: the job never left the ownership wait.
func TestOwnershipGateRestatesStandbyWhileTheResumedWaitDecides(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.standby()
	mark := len(h.statusFrames())

	entered, release := h.probe.holdCreate()
	t.Cleanup(release)
	uid := h.submit([]string{gateExternal, "update"},
		`{"update_every":1,"vnode":"missing","ha":{"name":"`+gateUnitName+`"}}`)
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
	code, body := h.result(uid)
	require.Equal(t, 503, code, body)
	gateReached(t, entered)

	enable := h.submit([]string{gateExternal, "enable"}, "")
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+enable+" ")
	require.Eventually(t, func() bool { return h.frameAfterResult(enable) != "" }, 5*time.Second, time.Millisecond)
	require.Equal(t, dyncfg.StatusStandby.String(), h.frameAfterResult(enable), "the enable's restatement")

	release()
	require.Eventually(t, func() bool { return len(h.statusFrames())-mark >= 3 }, 5*time.Second, time.Millisecond)
	require.Equal(t, slices.Repeat([]string{dyncfg.StatusStandby.String()}, 3), h.statusFrames()[mark:])

	h.consumer.grant(gateUnitID)
	h.running()
}

// A standby job that a change of its secret store stops and starts again
// still waits for ownership: until its resumed activation commits the wait
// again, a frame that restates it shows standby.
func TestOwnershipGateRestatesStandbyAcrossASecretStoreRestart(t *testing.T) {
	h := newGateHarnessWithStore(t)
	h.addShared(`,"option_str":"${store:vault:main:key}"`)
	h.standby()
	mark := len(h.statusFrames())

	entered, release := h.probe.holdCreate()
	t.Cleanup(release)
	update := h.submit([]string{"go.d:secretstore:vault:main", "update"}, `{"value":"new"}`)
	gateReached(t, entered)
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+update+" ")
	code, body := h.result(update)
	require.Equal(t, 200, code, body)

	enable := h.submit([]string{gateExternal, "enable"}, "")
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+enable+" ")
	require.Eventually(t, func() bool { return h.frameAfterResult(enable) != "" }, 5*time.Second, time.Millisecond)
	require.Equal(t, dyncfg.StatusStandby.String(), h.frameAfterResult(enable), "the enable's restatement")

	release()
	h.waitGraph(dyncfg.StatusAccepted)
	require.Never(t, func() bool { return slices.Contains(h.statusFrames()[mark:], dyncfg.StatusAccepted.String()) },
		200*time.Millisecond, time.Millisecond, "frames %v", h.statusFrames()[mark:])

	h.consumer.grant(gateUnitID)
	h.running()
}

// A change of its secret store also reaches a standby job whose activation was woken and decides again.
// The job never left the ownership wait, so every frame shows standby.
func TestOwnershipGateSecretStoreRestartOfADecidingWaitKeepsStandby(t *testing.T) {
	h := newGateHarnessWithStore(t)
	h.addShared(`,"option_str":"${store:vault:main:key}"`)
	h.standby()
	mark := len(h.statusFrames())

	entered, release := h.probe.holdCreate()
	t.Cleanup(release)
	h.generation.dyncfg.NotifyDependencyChanged("secretstore", "vault:main")
	gateReached(t, entered)
	update := h.submit([]string{"go.d:secretstore:vault:main", "update"}, `{"value":"new"}`)
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+update+" ")
	code, body := h.result(update)
	require.Equal(t, 200, code, body)

	release()
	// The stop of the dependent job and the wait it commits again.
	require.Eventually(t, func() bool { return len(h.statusFrames())-mark >= 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, slices.Repeat([]string{dyncfg.StatusStandby.String()}, 2), h.statusFrames()[mark:])

	h.consumer.grant(gateUnitID)
	h.running()
}

// The Agent repeats a restore whose reply it did not get. The repeated command changes nothing, so the job is
// published as standby also while its activation was woken and decides again.
func TestOwnershipGateRepeatedRestoreOfADecidingWaitKeepsStandby(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	h := newFakeConsumerHarness(t, &gateHarness{restores: true}, nil)
	restore := func() {
		uid := h.submit([]string{"go.d:collector:test", "restore", "g1t1", "1", "enabled", "saved", "job"},
			`{"update_every":1,"ha":{"name":"`+gateUnitName+`"}}`)
		h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
		code, body := h.result(uid)
		require.Equal(t, 202, code, body)
	}
	restore()
	h.standby()
	mark := len(h.statusFrames())

	entered, release := h.probe.holdCreate()
	t.Cleanup(release)
	h.generation.dyncfg.NotifyDependencyChanged(joboutput.OwnershipDependencyKind, gateJobID)
	gateReached(t, entered)
	restore()
	require.Eventually(t, func() bool { return len(h.statusFrames()) > mark }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{dyncfg.StatusStandby.String()}, h.statusFrames()[mark:])

	release()
	h.consumer.grant(gateUnitID)
	h.running()
}

func TestOwnershipGateRestartReachingStandbyAnswers503(t *testing.T) {
	h := newGateHarness(t)
	h.addShared("")
	h.consumer.grant(gateUnitID)
	h.running()
	entered, release := h.probe.holdInit()
	uid := h.submit([]string{gateExternal, "restart"}, "")
	gateReached(t, entered)
	h.consumer.lose(gateUnitID)
	release()
	h.output.waitContains(t, "FUNCTION_RESULT_BEGIN "+uid+" ")
	code, body := h.result(uid)
	require.Equal(t, 503, code)
	require.Contains(t, body, "standby")
	h.standby()
}

func TestOwnershipGateReloadKeepsUnits(t *testing.T) {
	shared := confgroup.Config{
		"module":          "test",
		"name":            "job",
		"update_every":    1,
		"ha":              map[string]any{"name": gateUnitName},
		"__source_type__": "user",
		"__source__":      "test",
		"__provider__":    "test",
	}
	h := newGateHarness(t, shared)
	h.consumer.grant(gateUnitID)
	h.running()

	// A kept job finds its unit registered and collected at every reload: it
	// does not wait, and the unit is never released.
	for range 2 {
		h.stopRun()
		mark := len(h.output.String())
		h.startRun(shared)
		h.running()
		require.NotContains(t, h.output.String()[mark:], "status standby")
		require.NotContains(t, h.output.String()[mark:], "create standby")
		_, registered := h.consumer.registered(gateJobID)
		require.True(t, registered)
	}
	require.Zero(t, h.consumer.released(gateJobID))
}
