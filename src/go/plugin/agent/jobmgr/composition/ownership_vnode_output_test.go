// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An installed job keeps writing the vnode it was built with while an edit
// that changes how the vnode's jobs are shared waits for the job's rebuild:
// its output never selects a node its claim does not hold. An edit that
// keeps the sharing, or any edit without an ownership gate, reaches the
// output on the next collection, as before.
//
// The job's lane is busy with an update held in Init, so the rebuild waits
// while the installed job keeps collecting.
func TestOwnershipNodeReshareKeepsBuiltVnodeOutput(t *testing.T) {
	tests := map[string]struct {
		ungated bool
		vnode   string // the vnode the job is built with
		edit    string // the vnode after the edit
		// live is what the next collection after the edit writes; empty
		// when the job keeps writing node A until its rebuild.
		live string
	}{
		"reshare": {
			vnode: vnodePayload(nodeGUIDA, `{"name":"old"}`),
			edit:  vnodePayload(nodeGUIDB, `{"name":"old"}`),
		},
		"hostname edit": {
			vnode: vnodePayload(nodeGUIDA, `{"name":"old"}`),
			edit:  `{"hostname":"db2","guid":"` + nodeGUIDA + `","stale_after":"60s","ha":{"name":"old"}}`,
			live:  "HOST_DEFINE '" + nodeGUIDA + "' 'db2'",
		},
		"unshared GUID edit": {
			vnode: vnodePayload(nodeGUIDA, ""),
			edit:  vnodePayload(nodeGUIDB, ""),
			live:  "HOST '" + nodeGUIDB + "'",
		},
		"unsharing without a gate": {
			ungated: true,
			vnode:   vnodePayload(nodeGUIDA, `{"name":"old"}`),
			edit:    vnodePayload(nodeGUIDB, ""),
			live:    "HOST '" + nodeGUIDB + "'",
		},
	}
	for _, variant := range []string{"V1", "V2"} {
		for name, test := range tests {
			t.Run(variant+"/"+name, func(t *testing.T) {
				setup := func(p *gateProbe) {
					p.charts = true
					p.v2 = variant == "V2"
				}
				var h *gateHarness
				if test.ungated {
					h = newUngatedHarness(t, setup)
				} else {
					h = newGateHarnessWith(t, setup)
				}
				code, _ := h.vnodeCommand("db", dyncfg.CommandAdd, test.vnode)
				require.Equal(t, 202, code)
				if !test.ungated {
					h.consumer.grant("manual:old")
				}
				h.addJob("job", `{"update_every":1,"vnode":"db"}`)
				h.waitGraph(dyncfg.StatusRunning)
				h.waitCollected(0, "HOST '"+nodeGUIDA+"'")

				entered, release := h.probe.holdInit()
				defer release()
				h.submit([]string{gateExternal, "update"}, `{"update_every":1,"vnode":"db","option_str":"next"}`)
				gateReached(t, entered)

				mark := len(h.output.String())
				code, _ = h.vnodeCommand("db", dyncfg.CommandUpdate, test.edit)
				require.Equal(t, 202, code)
				if test.live != "" {
					h.waitCollected(mark, test.live)
					return
				}
				// The installed job collects after the edit, still for node A,
				// while its registration still names node A.
				h.waitCollected(mark, "\nEND ")
				h.waitCollected(len(h.output.String()), "\nEND ")
				h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDA)
				require.NotContains(t, h.output.String()[mark:], nodeGUIDB, "the job wrote a node it does not hold")
				assert.Contains(t, h.output.String()[mark:], "HOST '"+nodeGUIDA+"'")

				// The rebuild registers node B and writes it.
				release()
				h.waitRegisteredNode(gateJobID, "manual:old", nodeGUIDB)
				h.waitGraph(dyncfg.StatusRunning)
				h.waitCollected(mark, "HOST '"+nodeGUIDB+"'")
				h.claimsAgree()
			})
		}
	}
}

// waitCollected advances the process clock until the output written after
// mark contains want.
func (h *gateHarness) waitCollected(mark int, want string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(h.output.String()[mark:], want) {
		if time.Now().After(deadline) {
			h.t.Fatalf("no %q in the output since %d: %q", want, mark, h.output.String()[mark:])
		}
		h.tick(1)
		time.Sleep(5 * time.Millisecond)
	}
}
