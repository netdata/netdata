// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
)

func TestAnswers(t *testing.T) {
	units := ownersvc.Units{
		Units: []ownersvc.Unit{{ID: "mine"}, {ID: "new"}, {ID: "only-here"}, {ID: "theirs"}},
	}
	decided := []decision.Unit{
		{ID: "mine", Owner: "a", Candidates: []string{"a", "b"}},
		{ID: "only-here", Candidates: []string{"a"}},
		{ID: "theirs", Owner: "b", Candidates: []string{"a", "b"}},
	}
	tests := map[string]struct {
		state decision.State
		want  map[string]ownership.Status
	}{
		"standby": {
			state: decision.StateStandby,
			// A unit the decision does not list yet gets no answer.
			want: map[string]ownership.Status{
				"mine":      ownership.StatusOwned,
				"only-here": ownership.StatusPending,
				"theirs":    ownership.StatusStandby,
			},
		},
		"forced standby answers every local unit STANDBY": {
			state: decision.StateForcedStandby,
			want: map[string]ownership.Status{
				"mine":      ownership.StatusStandby,
				"new":       ownership.StatusStandby,
				"only-here": ownership.StatusStandby,
				"theirs":    ownership.StatusStandby,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			d := decision.Decision{
				Self: decision.Member{
					ID:    "a",
					State: tc.state,
				},
				Units: decided,
			}
			assert.Equal(t, tc.want, answers(d, units))
		})
	}
}
