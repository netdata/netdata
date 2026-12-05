// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"fmt"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

// BenchmarkNodeRuleUnsharedVnodeJobs admits n jobs without ha, each on its
// own configured vnode, as a plugin start or reload does: the node rule
// check, the node-only claim the install commit derives, and the holding its
// hook records. One op is the whole admission. The check reads only the jobs
// of the job's node, so the total grows linearly with n. The nogate variant
// runs without an ownership gate, as a released Agent does: no check, only the
// claim and the holding. ns/op is a dev-machine trend, not a gate.
func BenchmarkNodeRuleUnsharedVnodeJobs(b *testing.B) {
	for _, gated := range []bool{true, false} {
		for _, n := range []int{100, 1000, 5000} {
			name := fmt.Sprintf("jobs=%d", n)
			if !gated {
				name = "nogate/" + name
			}
			b.Run(name, func(b *testing.B) { benchmarkUnsharedVnodeJobs(b, n, gated) })
		}
	}
}

func benchmarkUnsharedVnodeJobs(b *testing.B, n int, gated bool) {
	configs := make(map[string]*vnodes.Config, n)
	names := make([]string, n)
	for i := range n {
		name := fmt.Sprintf("vnode%d", i)
		names[i] = name
		configs[name] = &vnodes.Config{
			VirtualNode: vnodes.VirtualNode{
				Name:     name,
				Hostname: name,
				GUID:     fmt.Sprintf("22222222-2222-2222-2222-%012d", i),
				Labels: map[string]string{
					"region": "eu",
					"role":   "db",
					"env":    "prod",
				},
			},
		}
	}
	holdings := make([]*nodeHolding, n)
	for i, name := range names {
		holdings[i] = &nodeHolding{
			label: fmt.Sprintf("m:job%d", i),
			vnode: name,
		}
	}
	ids := make([]string, n)
	deltas := make([]*candidateDelta, n)
	for i := range n {
		ids[i] = fmt.Sprintf("m_job%d", i)
		config := confgroup.Config{
			"module": "m",
			"name":   fmt.Sprintf("job%d", i),
			"vnode":  names[i],
		}
		deltas[i] = &candidateDelta{
			after: &candidateRecord{
				Binding:    &candidateBinding{Config: config},
				Enablement: candidateEnabled,
				Phase:      candidateRunning,
			},
			resolution: ownershipResolution{
				known:  true,
				config: config,
				node:   holdings[i],
				ruled:  true,
			},
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		dcjc := newNodeRuleController(configs)
		if !gated {
			dcjc.factory.config.Ownership = nil
		}
		for i, h := range holdings {
			if err := dcjc.checkNodeRule(ids[i], h); err != nil {
				b.Fatal(err)
			}
			claim := nextClaim(nil, deltas[i], false)
			dcjc.holdNode(ids[i], claim.node)
		}
	}
}
