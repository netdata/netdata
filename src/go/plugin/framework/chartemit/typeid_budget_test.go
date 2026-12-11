// SPDX-License-Identifier: GPL-3.0-or-later

package chartemit

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

func TestValidateTypeIDBudget(t *testing.T) {
	// "job." leaves this many bytes for the chart ID.
	const budget = maxTypeIDLen - len("job") - 1
	fits := strings.Repeat("a", budget)
	over := strings.Repeat("b", budget+1)
	overOther := strings.Repeat("c", budget+1)
	budgetErr := func(id string) string {
		return fmt.Sprintf("%v (%d): job.%s", ErrTypeIDBudgetExceeded, maxTypeIDLen, id)
	}

	tests := map[string]struct {
		typeID  string
		actions []EngineAction
		wantErr string
	}{
		"empty plan": {
			typeID: "job",
		},
		"chart ID at the budget": {
			typeID: "job",
			actions: []EngineAction{
				chartengine.CreateChartAction{ChartID: fits},
				chartengine.CreateDimensionAction{ChartID: fits},
				chartengine.UpdateChartLabelsAction{ChartID: fits},
				chartengine.UpdateChartAction{ChartID: fits},
				chartengine.RemoveDimensionAction{ChartID: fits},
				chartengine.RemoveChartAction{ChartID: fits},
			},
		},
		"created chart over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.CreateChartAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"created dimension over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.CreateDimensionAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"label update over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.UpdateChartLabelsAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"value update over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.UpdateChartAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"removed dimension over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.RemoveDimensionAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"removed chart over the budget": {
			typeID:  "job",
			actions: []EngineAction{chartengine.RemoveChartAction{ChartID: over}},
			wantErr: budgetErr(over),
		},
		"raw ID over the budget fits once sanitized": {
			typeID: "job",
			actions: []EngineAction{
				chartengine.UpdateChartAction{ChartID: fits[:budget-1] + "'" + "a"},
				chartengine.RemoveChartAction{ChartID: " " + fits + "\t"},
			},
		},
		"error names the sanitized ID": {
			typeID:  "job",
			actions: []EngineAction{chartengine.CreateChartAction{ChartID: over + "'\x00 "}},
			wantErr: budgetErr(over),
		},
		"type ID is sanitized before the budget is computed": {
			typeID:  " jo'b ",
			actions: []EngineAction{chartengine.UpdateChartAction{ChartID: fits}},
		},
		"long type ID leaves less room": {
			typeID:  "jobs",
			actions: []EngineAction{chartengine.UpdateChartAction{ChartID: fits}},
			wantErr: fmt.Sprintf("%v (%d): jobs.%s", ErrTypeIDBudgetExceeded, maxTypeIDLen, fits),
		},
		"removals and updates within the budget": {
			typeID: "job",
			actions: []EngineAction{
				chartengine.UpdateChartAction{ChartID: "updated"},
				chartengine.RemoveDimensionAction{ChartID: fits},
				chartengine.UpdateChartAction{ChartID: fits},
				chartengine.RemoveChartAction{ChartID: "removed"},
			},
		},
		"several violating charts name the first in plan order": {
			typeID: "job",
			actions: []EngineAction{
				chartengine.UpdateChartAction{ChartID: "updated"},
				chartengine.RemoveChartAction{ChartID: overOther},
				chartengine.UpdateChartAction{ChartID: fits},
				chartengine.CreateChartAction{ChartID: over},
				chartengine.CreateDimensionAction{ChartID: over},
			},
			wantErr: budgetErr(overOther),
		},
		"actions the emitter ignores are not checked": {
			typeID:  "job",
			actions: []EngineAction{&chartengine.UpdateChartAction{ChartID: over}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := validateTypeIDBudget(tc.typeID, tc.actions)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrTypeIDBudgetExceeded)
			assert.Equal(t, tc.wantErr, err.Error())

			// ApplyPlan and InspectPlan reject the plan before writing anything.
			var buf bytes.Buffer
			env := EmitEnv{TypeID: tc.typeID, CollectedAt: testSample}
			assert.ErrorIs(t, ApplyPlan(netdataapi.New(&buf), Plan{Actions: tc.actions}, env), ErrTypeIDBudgetExceeded)
			assert.Empty(t, buf.String())
			_, err = InspectPlan(Plan{Actions: tc.actions}, env)
			assert.ErrorIs(t, err, ErrTypeIDBudgetExceeded)
		})
	}
}
