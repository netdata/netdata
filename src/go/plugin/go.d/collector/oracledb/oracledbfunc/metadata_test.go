// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The Live Data section of the integration page documents every Function the collector registers, with the
// parameters and columns the code declares. Top Queries returns only the columns that the server's V$SQLSTATS offers,
// and the page documents all of them, so the page is compared with the full column definitions instead of one
// server's response. Columns are documented by the headers the table shows.
func TestMetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	columns := map[string][]queryColumn{
		topQueriesMethodID:     topQueriesColumns,
		runningQueriesMethodID: runningQueriesColumns,
	}
	var implemented []collecttest.ImplementedFunction
	for _, method := range Methods() {
		params := slices.Clone(method.RequiredParams)
		for i, param := range params {
			if param.ID == "__sort" {
				// The sort choices are the sortable columns; the page describes them instead of listing them.
				params[i].Options = nil
			}
		}
		implemented = append(implemented, collecttest.ImplementedFunction{
			ID:         method.ID,
			PublicName: funcapi.FunctionName("oracledb", method),
			Parameters: params,
			Columns:    pageColumns(t, columnSet(columns[method.ID]).BuildColumns()),
		})
	}
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(module.Functions, implemented, true))
}

// pageColumns returns the columns of a table as the page documents them: header, type, unit and visibility, in index
// order.
func pageColumns(t *testing.T, columns map[string]any) []collecttest.MetadataFunctionColumn {
	t.Helper()
	require.NotEmpty(t, columns)
	documented, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{
		Status:  200,
		Columns: columns,
	})
	require.NoError(t, err)
	for i, column := range documented {
		header, ok := columns[column.Name].(map[string]any)["name"].(string)
		require.True(t, ok, "column %s has no header", column.Name)
		documented[i].Name = header
	}
	return documented
}
