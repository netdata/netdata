// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanSelectorRelations(t *testing.T) {
	type relation struct {
		DependsOn       []string
		UnsetOnNotFound bool
		AcceptsUnlisted bool
	}
	relations := func(params []funcapi.ParamConfig) map[string]relation {
		out := make(map[string]relation, len(params))
		for _, param := range params {
			out[param.ID] = relation{
				DependsOn:       param.DependsOn,
				UnsetOnNotFound: param.UnsetOnNotFound,
				AcceptsUnlisted: param.AcceptsUnlisted,
			}
		}
		return out
	}
	want := map[string]relation{
		paramStatement: {DependsOn: []string{funcapi.JobParamID}, UnsetOnNotFound: true, AcceptsUnlisted: true},
		paramPlan:      {DependsOn: []string{paramStatement}, UnsetOnNotFound: true, AcceptsUnlisted: true},
	}

	declared := queryPlanFunctionConfig().RequiredParams
	assert.Equal(t, want, relations(declared), "info without a job")
	assert.Equal(t, want, relations((&queryPlanRequest{}).selector()), "data responses")
	require.NoError(t, funcapi.ValidateParamDependencies(declared))
}
