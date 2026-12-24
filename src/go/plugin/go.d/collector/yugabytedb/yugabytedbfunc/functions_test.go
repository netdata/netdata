// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestYugabyteDBMethods(t *testing.T) {
	methods := Methods()
	require.Len(t, methods, 2)

	for _, method := range methods {
		assert.NotEmpty(t, method.ID)
		assert.NotEmpty(t, method.Name)
		assert.NotEmpty(t, method.RequiredParams)

		var sortParam *funcapi.ParamConfig
		for i := range method.RequiredParams {
			if method.RequiredParams[i].ID == "__sort" {
				sortParam = &method.RequiredParams[i]
				break
			}
		}
		require.NotNil(t, sortParam, "expected __sort required param")
		assert.NotEmpty(t, sortParam.Options)
	}
}

func TestYugabyteDBTopColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"queryId", "query", "calls", "totalTime"}

	cs := funcapi.Columns(topQueriesColumns, func(c topQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func TestYugabyteDBRunningColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"pid", "query", "elapsedMs"}

	cs := funcapi.Columns(
		runningQueriesColumns,
		func(c runningQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta },
	)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}
