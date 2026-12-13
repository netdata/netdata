// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// A job that loses its unit reconciles its job config lifecycle without a
// runtime. That is how a module withdraws what its running job published:
// snmp removes the device from its store, so a former owner stops
// attributing traps to it and stops polling it for topology.
func TestOwnershipGateStandbyReconcilesLifecycleWithoutRuntime(t *testing.T) {
	hook := &runtimeLifecycleHook{}
	h := newGateHarnessWith(t, func(p *gateProbe) { p.jobConfigLifecycle = hook })
	h.addShared("")
	h.standby()

	h.consumer.grant(gateUnitID)
	h.running()
	require.Eventually(t, func() bool { return hook.last() == "runtime" }, 5*time.Second, time.Millisecond,
		"the running job reconciles with its runtime")

	h.consumer.lose(gateUnitID)
	h.standby()
	require.Eventually(t, func() bool { return hook.last() == "none" }, 5*time.Second, time.Millisecond,
		"the standby job reconciles without a runtime")
	require.Zero(t, hook.removes(), "a standby job keeps its config")
}

type runtimeLifecycleSnapshot struct {
	id collectorapi.JobConfigIdentity
}

func (s runtimeLifecycleSnapshot) Identity() collectorapi.JobConfigIdentity { return s.id }

// runtimeLifecycleHook records whether each Reconcile had a runtime job.
type runtimeLifecycleHook struct {
	mu         sync.Mutex
	reconciles []string // "runtime" or "none", in order
	removed    int
}

func (*runtimeLifecycleHook) Project(
	id collectorapi.JobConfigIdentity,
	_ map[string]any,
) collectorapi.JobConfigLifecycleSnapshot {
	return runtimeLifecycleSnapshot{id}
}

func (*runtimeLifecycleHook) Bind(collectorapi.JobConfigIdentity, collectorapi.RuntimeJob) {}

func (*runtimeLifecycleHook) Capture(
	id collectorapi.JobConfigIdentity,
	_ collectorapi.RuntimeJob,
) collectorapi.JobConfigLifecycleSnapshot {
	return runtimeLifecycleSnapshot{id}
}

func (h *runtimeLifecycleHook) Reconcile(
	_ collectorapi.JobConfigIdentity,
	_ collectorapi.JobConfigLifecycleSnapshot,
	job collectorapi.RuntimeJob,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if job != nil {
		h.reconciles = append(h.reconciles, "runtime")
	} else {
		h.reconciles = append(h.reconciles, "none")
	}
}

func (h *runtimeLifecycleHook) Remove(collectorapi.JobConfigIdentity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removed++
}

func (h *runtimeLifecycleHook) last() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.reconciles) == 0 {
		return ""
	}
	return h.reconciles[len(h.reconciles)-1]
}

func (h *runtimeLifecycleHook) removes() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.removed
}
