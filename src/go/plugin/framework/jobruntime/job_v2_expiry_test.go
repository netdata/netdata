// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobV2ChartExpiryOnWire(t *testing.T) {
	const peer = "'module_job.win_nic_traffic_eth1'"
	const chart = "CHART " + peer
	const sample = "BEGIN " + peer

	for name, tc := range map[string]struct {
		failures       int
		rejected       int
		omissions      int
		empty          bool
		wantObsoleteOn int // one-based omission, zero if the chart survives
	}{
		"peer returns after one successful omission": {failures: 8, omissions: 1},
		"peer expires on fifth successful omission":  {failures: 8, omissions: 5, wantObsoleteOn: 5},
		"empty successful collections count":         {empty: true, omissions: 5, wantObsoleteOn: 5},
		"rejected presence does not refresh peer":    {rejected: 4, omissions: 1, wantObsoleteOn: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := metrix.NewCollectorStore()
			meter := store.Write().SnapshotMeter("")
			rx := meter.Counter("windows_net_bytes_received_total")
			nics := []string{"eth0", "eth1"}
			var collectErr error
			mod := &mockModuleV2{
				store:    store,
				template: chartTemplateV2Dynamic(),
				collectFunc: func(context.Context) error {
					if collectErr != nil {
						return collectErr
					}
					for _, nic := range nics {
						rx.ObserveTotal(100, meter.LabelSet(metrix.Label{
							Key:   "nic",
							Value: nic,
						}))
					}
					return nil
				},
			}
			out := &selectiveNativeOutput{}
			job := newTestJobV2(mod, out)
			require.NoError(t, job.AutoDetectionManaged(context.Background()))
			poll := func() string {
				out.Reset()
				job.runOnce()
				return out.String()
			}
			require.Contains(t, poll(), chart)

			collectErr = errors.New("poll failed")
			for range tc.failures {
				assert.NotContains(t, poll(), peer)
			}
			collectErr = nil
			out.reject = sample
			for range tc.rejected {
				assert.NotContains(t, poll(), peer)
			}
			out.reject = ""

			nics = []string{"eth0"}
			if tc.empty {
				nics = nil
			}
			for omission := 1; omission <= tc.omissions; omission++ {
				wire := poll()
				if !tc.empty {
					assert.Contains(t, wire, "BEGIN 'module_job.win_nic_traffic_eth0'")
				}
				assert.NotContains(t, wire, sample)
				if omission == tc.wantObsoleteOn {
					require.Regexp(t, chart+" [^\n]*'obsolete'", wire)
				} else {
					assert.NotContains(t, wire, chart)
				}
			}
			nics = []string{"eth0", "eth1"}
			wire := poll()
			assert.Contains(t, wire, sample)
			assert.Equal(t, tc.wantObsoleteOn != 0, strings.Contains(wire, chart))
		})
	}
}
