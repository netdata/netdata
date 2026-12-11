// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type scenarioStep struct {
	do   action
	run  time.Duration
	want map[string]memberView
}

func TestScenarios(t *testing.T) {
	// The pair: members a and b share unit s; ua is only on a and ub only on b. With equal epochs a ranks first.
	pairEpochs := map[string]uint64{"a": 0, "b": 0}
	pairUnits := map[string][]string{"a": {"s", "ua"}, "b": {"s", "ub"}}

	aActive := memberView{
		State:  StateActive,
		Epoch:  1,
		Active: "a",
		Owned:  []string{"s", "ua"},
	}
	bStandby := memberView{
		State:  StateStandby,
		Epoch:  0,
		Active: "a",
		Owned:  []string{"ub"},
	}
	// Members start pending, a takes over when the hold-down ends, and b sees it one round later.
	pairConverged := scenarioStep{
		run:  6 * time.Second,
		want: map[string]memberView{"a": aActive, "b": bStandby},
	}

	quiet := time.Minute

	tests := map[string]struct {
		epochs map[string]uint64
		units  map[string][]string
		setup  action
		steps  []scenarioStep
		// noDoubleActive asserts that no round ever ended with two members in StateActive.
		noDoubleActive bool
	}{
		"start alone": {
			epochs: map[string]uint64{"a": 0},
			units:  map[string][]string{"a": {"u1", "u2"}},
			steps: []scenarioStep{
				{run: 4 * time.Second, want: map[string]memberView{
					"a": {State: StatePending},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"u1", "u2"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"u1", "u2"}},
				}},
			},
			noDoubleActive: true,
		},
		"two members start together": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				{run: 4 * time.Second, want: map[string]memberView{
					"a": {State: StatePending},
					"b": {State: StatePending},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StatePending},
				}},
				{run: time.Second, want: map[string]memberView{"a": aActive, "b": bStandby}},
				{run: quiet, want: map[string]memberView{"a": aActive, "b": bStandby}},
			},
			noDoubleActive: true,
		},
		"owner loss, then the old owner restarts without failback": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: crash("a"), run: time.Second, want: map[string]memberView{
					// b keeps the unit it owned and claims nothing while it waits.
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: 4 * time.Second, want: map[string]memberView{
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: restart("a"), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
			noDoubleActive: true,
		},
		"partition makes both active, heal keeps the higher epoch": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: cutLink("a", "b"), run: time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: 5 * time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: healLink("a", "b"), run: time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					// b still sees what a published before it stepped down.
					"b": {State: StateActive, Epoch: 2, Active: "b", Split: true, Owned: []string{"s", "ub"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
		},
		"active member restarts within the hold-down and takes the role back": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: actions(crash("a"), restart("a")), run: time.Second, want: map[string]memberView{
					"a": {State: StatePending, Epoch: 1},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: 4 * time.Second, want: map[string]memberView{
					// a ranks first by its persisted epoch, so b defers to it.
					"a": {State: StateActive, Epoch: 2, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 2, Active: "a", Owned: []string{"s", "ua"}},
					"b": bStandby,
				}},
			},
			noDoubleActive: true,
		},
		"standby member restarts": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: actions(crash("b"), restart("b")), run: time.Second, want: map[string]memberView{
					"a": aActive,
					"b": bStandby,
				}},
				{run: quiet, want: map[string]memberView{"a": aActive, "b": bStandby}},
			},
			noDoubleActive: true,
		},
		"owner pauses shorter than the hold-down": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: pause("a"), run: 3 * time.Second, want: map[string]memberView{
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{do: resume("a"), run: 2 * time.Second, want: map[string]memberView{"a": aActive, "b": bStandby}},
			},
			noDoubleActive: true,
		},
		"owner pauses and resumes after its peer took over": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: pause("a"), run: 6 * time.Second, want: map[string]memberView{
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: resume("a"), run: time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
			noDoubleActive: true,
		},
		"link flaps shorter than the hold-down move nothing": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: cutLink("a", "b"), run: 3 * time.Second},
				{do: healLink("a", "b"), run: 2 * time.Second},
				{do: cutLink("a", "b"), run: 4 * time.Second},
				{do: healLink("a", "b"), run: time.Second},
				{do: cutLink("a", "b"), run: 4 * time.Second},
				{
					do:   healLink("a", "b"),
					run:  2 * time.Second,
					want: map[string]memberView{"a": aActive, "b": bStandby},
				},
				{run: quiet, want: map[string]memberView{"a": aActive, "b": bStandby}},
			},
			noDoubleActive: true,
		},
		"link flaps longer than the hold-down settle after the last heal": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: cutLink("a", "b"), run: 6 * time.Second},
				{do: healLink("a", "b"), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: cutLink("a", "b"), run: 6 * time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: healLink("a", "b"), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateStandby, Epoch: 2, Active: "a", Owned: []string{"ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateStandby, Epoch: 2, Active: "a", Owned: []string{"ub"}},
				}},
			},
		},
		"unit list changes at run time": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: setUnits("b", "s", "ub", "x"), run: 2 * time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StateStandby, Active: "a", Owned: []string{"ub", "x"}},
				}},
				{do: setUnits("a", "s", "ua", "x"), run: time.Second, want: map[string]memberView{
					// The one move without a failure: the active member starts to have a unit another member
					// collects. b has not seen a's new list yet, so both own x for one round.
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s", "ua", "x"}},
					"b": {State: StateStandby, Active: "a", Owned: []string{"ub", "x"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s", "ua", "x"}},
					"b": bStandby,
				}},
				{do: setUnits("a", "s", "ua"), run: 2 * time.Second, want: map[string]memberView{
					// A unit leaves the member's list as soon as its last local lease ends; the other holder takes it.
					"a": aActive,
					"b": {State: StateStandby, Active: "a", Owned: []string{"ub", "x"}},
				}},
			},
		},
		"handover to the standby member": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: promote("b"), run: time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StateActive, Epoch: 2, Active: "b", Split: true, Owned: []string{"s", "ub"}},
				}},
				{run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
		},
		"unit the active member lacks stays with its collector when a higher-ranked holder returns": {
			epochs: map[string]uint64{"a": 0, "b": 0, "c": 0},
			units:  map[string][]string{"a": {"s"}, "b": {"s", "bc"}, "c": {"s", "bc"}},
			steps: []scenarioStep{
				{run: 6 * time.Second, want: map[string]memberView{
					// Nobody collects bc yet, so the first-ranked holder takes it.
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"b": {State: StateStandby, Active: "a", Owned: []string{"bc"}},
					"c": {State: StateStandby, Active: "a"},
				}},
				{do: crash("b"), run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"c": {State: StateStandby, Active: "a", Owned: []string{"bc"}},
				}},
				{do: restart("b"), run: 2 * time.Second, want: map[string]memberView{
					// b ranks above c but takes nothing back: c collects bc.
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"b": {State: StateStandby, Active: "a"},
					"c": {State: StateStandby, Active: "a", Owned: []string{"bc"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"b": {State: StateStandby, Active: "a"},
					"c": {State: StateStandby, Active: "a", Owned: []string{"bc"}},
				}},
			},
			noDoubleActive: true,
		},
		"two collectors of one unit after a heal: the first-ranked keeps it": {
			// x is on b and d only. The partition {a, b} | {c, d} gives each side its own collector of x.
			epochs: map[string]uint64{"a": 0, "b": 0, "c": 0, "d": 0},
			units:  map[string][]string{"a": {"s"}, "b": {"s", "x"}, "c": {"s"}, "d": {"s", "x"}},
			steps: []scenarioStep{
				{run: 6 * time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"b": {State: StateStandby, Active: "a", Owned: []string{"x"}},
					"c": {State: StateStandby, Active: "a"},
					"d": {State: StateStandby, Active: "a"},
				}},
				{
					do:  actions(cutLink("a", "c"), cutLink("a", "d"), cutLink("b", "c"), cutLink("b", "d")),
					run: 7 * time.Second,
					want: map[string]memberView{
						"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
						"b": {State: StateStandby, Active: "a", Owned: []string{"x"}},
						"c": {State: StateActive, Epoch: 2, Active: "c", Owned: []string{"s"}},
						"d": {State: StateStandby, Active: "c", Owned: []string{"x"}},
					},
				},
				{
					do:  actions(healLink("a", "c"), healLink("a", "d"), healLink("b", "c"), healLink("b", "d")),
					run: 2 * time.Second,
					want: map[string]memberView{
						// b and d both claimed x; b ranks first, so d lets it go.
						"a": {State: StateStandby, Epoch: 1, Active: "c"},
						"b": {State: StateStandby, Active: "c", Owned: []string{"x"}},
						"c": {State: StateActive, Epoch: 2, Active: "c", Owned: []string{"s"}},
						"d": {State: StateStandby, Active: "c"},
					},
				},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "c"},
					"b": {State: StateStandby, Active: "c", Owned: []string{"x"}},
					"c": {State: StateActive, Epoch: 2, Active: "c", Owned: []string{"s"}},
					"d": {State: StateStandby, Active: "c"},
				}},
			},
		},
		"member that sees only a standby peer takes over after the hold-down": {
			epochs: map[string]uint64{"a": 0, "b": 0, "c": 5},
			units:  map[string][]string{"a": {"s"}, "b": {"s"}, "c": {"s"}},
			setup:  cutLink("b", "c"),
			steps: []scenarioStep{
				{run: 6 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Active: "c"},
					// b defers to a while a is pending and ranks first.
					"b": {State: StatePending},
					"c": {State: StateActive, Epoch: 6, Active: "c", Owned: []string{"s"}},
				}},
				{run: time.Second, want: map[string]memberView{
					// a is standby: it sees c active, which b cannot see.
					"a": {State: StateStandby, Active: "c"},
					"b": {State: StateActive, Epoch: 1, Active: "b", Owned: []string{"s"}},
					"c": {State: StateActive, Epoch: 6, Active: "c", Owned: []string{"s"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Active: "c", Split: true},
					"b": {State: StateActive, Epoch: 1, Active: "b", Owned: []string{"s"}},
					"c": {State: StateActive, Epoch: 6, Active: "c", Owned: []string{"s"}},
				}},
				{do: healLink("b", "c"), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Active: "c"},
					"b": {State: StateStandby, Epoch: 1, Active: "c"},
					"c": {State: StateActive, Epoch: 6, Active: "c", Owned: []string{"s"}},
				}},
			},
		},
		"stalled higher-ranked pending member delays takeover to twice the hold-down": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				{run: time.Second},
				{do: stall("a"), run: 8 * time.Second, want: map[string]memberView{
					"a": {State: StatePending},
					"b": {State: StatePending},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StatePending},
					"b": {State: StateActive, Epoch: 1, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: unstall("a"), run: time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 1, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 1, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
			noDoubleActive: true,
		},
		"holding the active member hands the group over after one hold-down": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: hold("a"), run: time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": bStandby,
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: 5 * time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					// Unit ua only the held member has: nobody collects it.
					"a": {State: StateForcedStandby, Epoch: 1, Active: "b"},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
			noDoubleActive: true,
		},
		"a held standby member does not delay the takeover of another": {
			epochs: map[string]uint64{"a": 0, "b": 0, "c": 0},
			units:  map[string][]string{"a": {"s"}, "b": {"s"}, "c": {"s"}},
			steps: []scenarioStep{
				{run: 6 * time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 1, Active: "a", Owned: []string{"s"}},
					"b": {State: StateStandby, Active: "a"},
					"c": {State: StateStandby, Active: "a"},
				}},
				// b ranks above c, but in forced standby it is not pending, so c waits one hold-down, not two.
				{do: actions(hold("b"), crash("a")), run: time.Second, want: map[string]memberView{
					"b": {State: StateForcedStandby},
					"c": {State: StatePending},
				}},
				{run: 4 * time.Second, want: map[string]memberView{
					"b": {State: StateForcedStandby},
					"c": {State: StatePending},
				}},
				{run: time.Second, want: map[string]memberView{
					"b": {State: StateForcedStandby},
					"c": {State: StateActive, Epoch: 2, Active: "c", Owned: []string{"s"}},
				}},
				{run: quiet, want: map[string]memberView{
					"b": {State: StateForcedStandby, Active: "c"},
					"c": {State: StateActive, Epoch: 2, Active: "c", Owned: []string{"s"}},
				}},
			},
			noDoubleActive: true,
		},
		"with every member held none is active and no unit has an owner": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: actions(hold("a"), hold("b")), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": {State: StateForcedStandby},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": {State: StateForcedStandby},
				}},
			},
			noDoubleActive: true,
		},
		"a takeover on a held member ends its hold": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: hold("b"), run: 2 * time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StateForcedStandby, Active: "a"},
				}},
				{do: promote("b"), run: time.Second, want: map[string]memberView{
					"a": aActive,
					"b": {State: StateActive, Epoch: 2, Active: "b", Split: true, Owned: []string{"s", "ub"}},
				}},
				{run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateStandby, Epoch: 1, Active: "b", Owned: []string{"ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
			},
		},
		"a member released during an election ranks first and wins it": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: hold("a"), run: 2 * time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				// a waits a full hold-down from its release; b defers to it as a higher-ranked pending member.
				{do: release("a"), run: time.Second, want: map[string]memberView{
					"a": {State: StatePending, Epoch: 1},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: 4 * time.Second, want: map[string]memberView{
					"a": {State: StatePending, Epoch: 1},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 2, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StatePending, Owned: []string{"ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 2, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateStandby, Active: "a", Owned: []string{"ub"}},
				}},
			},
			noDoubleActive: true,
		},
		"a member released during a partition follows the partition rules": {
			epochs: pairEpochs,
			units:  pairUnits,
			steps: []scenarioStep{
				pairConverged,
				{do: hold("a"), run: 8 * time.Second, want: map[string]memberView{
					"a": {State: StateForcedStandby, Epoch: 1, Active: "b"},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: actions(cutLink("a", "b"), release("a")), run: time.Second, want: map[string]memberView{
					"a": {State: StatePending, Epoch: 1},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				// a takes over above the epoch it saw while held.
				{run: 5 * time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateActive, Epoch: 2, Active: "b", Owned: []string{"s", "ub"}},
				}},
				{do: healLink("a", "b"), run: time.Second, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Split: true, Owned: []string{"s", "ua"}},
					"b": {State: StateStandby, Epoch: 2, Active: "a", Owned: []string{"ub"}},
				}},
				{run: quiet, want: map[string]memberView{
					"a": {State: StateActive, Epoch: 3, Active: "a", Owned: []string{"s", "ua"}},
					"b": {State: StateStandby, Epoch: 2, Active: "a", Owned: []string{"ub"}},
				}},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, tc.epochs, tc.units)
			if tc.setup != nil {
				tc.setup(c)
			}
			for i, step := range tc.steps {
				if step.do != nil {
					step.do(c)
				}
				c.run(step.run)
				if step.want != nil {
					assert.Equalf(t, step.want, c.views(), "step %d at %s", i, c.now.Sub(testStart))
				}
			}
			if tc.noDoubleActive {
				assert.Zero(t, c.doubleActiveTicks, "rounds with two active members")
			}
		})
	}
}

func TestScenarioUnitTable(t *testing.T) {
	c := newCluster(t, map[string]uint64{"a": 0, "b": 0}, map[string][]string{"a": {"s", "ua"}, "b": {"s", "ub"}})
	c.run(6 * time.Second)

	want := []Unit{
		{ID: "s", Owner: "a", Candidates: []string{"a", "b"}},
		{ID: "ua", Owner: "a", Candidates: []string{"a"}},
		{ID: "ub", Owner: "b", Candidates: []string{"b"}},
	}
	for _, id := range []string{"a", "b"} {
		assert.Equalf(t, want, c.nodes[id].last.Units, "units seen by %s", id)
	}

	single := map[string]bool{}
	for _, u := range c.nodes["a"].last.Units {
		single[u.ID] = u.SingleCandidate()
	}
	assert.Equal(t, map[string]bool{"s": false, "ua": true, "ub": true}, single)
}
