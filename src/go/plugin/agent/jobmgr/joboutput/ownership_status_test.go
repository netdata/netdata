// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/require"
)

// Status publication with a gate configured reads the job's committed wait
// without allocating: every accepted frame of every job takes this path.
func TestOwnershipStatusAllocatesNothing(t *testing.T) {
	tests := map[string]struct {
		outcome   candidateOutcome
		published dyncfg.Status
		restated  dyncfg.Status
	}{
		"admitted job": {
			outcome:   candidateOutcome{Kind: candidateAdmitted},
			published: dyncfg.StatusAccepted,
			restated:  dyncfg.StatusAccepted,
		},
		// No parked activation: a preflight suspended it. Only a restatement
		// still shows the wait.
		"ownership wait with a suspended activation": {
			outcome: candidateOutcome{
				Kind:          candidateWaiting,
				Listed:        true,
				AdmitWaiting:  true,
				OwnershipWait: true,
			},
			published: dyncfg.StatusAccepted,
			restated:  dyncfg.StatusStandby,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newCandidateController(1)
			inv := candidateTestInventory(1, true, candidateTestConfig("source", "a"))
			work := candidateInventory(t, c, inv, 0).Decision.Work
			candidateResult(t, c, work, test.outcome, 0)
			dcjc := &DynCfgJobController{
				factory: &Factory{
					config: FactoryConfig{
						Ownership: countingOwnershipGate{calls: &atomic.Int64{}},
					},
				},
				candidates: c,
				scheduler:  newTestScheduler(t),
			}

			require.Equal(t, test.published, dcjc.publishedStatus("test_job", dyncfg.StatusAccepted))
			require.Equal(t, test.restated, dcjc.restatedStatus("test_job", dyncfg.StatusAccepted))
			allocs := testing.AllocsPerRun(100, func() {
				dcjc.publishedStatus("test_job", dyncfg.StatusAccepted)
				dcjc.restatedStatus("test_job", dyncfg.StatusAccepted)
			})
			require.Zero(t, allocs)
		})
	}
}
