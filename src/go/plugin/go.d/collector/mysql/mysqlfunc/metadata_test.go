// SPDX-License-Identifier: GPL-3.0-or-later

package mysqlfunc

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
// parameters and columns the code declares. Top Queries returns only the columns that the server's digest table offers,
// and the page documents all of them, so the page is compared with the full column definitions instead of one
// server's response. Deadlock Info and Error Info columns are documented by their keys, which the table shows as
// headers; Top Queries columns by their name fields.
func TestMetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)

	tables := map[string]map[string]any{
		topQueriesMethodID: (*funcTopQueries)(nil).
			columnSet(slices.Concat(topQueriesColumns, mysqlErrorAttributionColumns())).BuildColumns(),
		deadlockInfoMethodID: deadlockColumnSet(deadlockColumns).BuildColumns(),
		errorInfoMethodID:    errorInfoColumnSet(errorInfoColumns).BuildColumns(),
	}
	var implemented []collecttest.ImplementedFunction
	for _, method := range Methods() {
		params := slices.Clone(method.RequiredParams)
		for i, param := range params {
			if param.ID == topQueriesParamSort {
				// The sort choices are the sortable columns the server offers; the page describes them instead of
				// listing them.
				params[i].Options = nil
			}
		}
		implemented = append(implemented, collecttest.ImplementedFunction{
			ID:         method.ID,
			PublicName: funcapi.FunctionName("mysql", method),
			Parameters: params,
			Columns:    pageColumns(t, tables[method.ID], method.ID == topQueriesMethodID),
		})
	}

	for _, id := range []string{
		"collector-go.d.plugin-mysql",
		"collector-go.d.plugin-mariadb",
		"collector-go.d.plugin-percona_mysql",
	} {
		t.Run(id, func(t *testing.T) {
			module, err := collecttest.DecodeMetadataModule(data, id)
			require.NoError(t, err)
			assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(module.Functions, implemented, true))
		})
	}
}

// pageColumns returns the columns of a table as the page documents them: key, or name field with byName, type, unit
// and visibility, in index order.
func pageColumns(t *testing.T, columns map[string]any, byName bool) []collecttest.MetadataFunctionColumn {
	t.Helper()
	require.NotEmpty(t, columns)
	documented, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{
		Status:  200,
		Columns: columns,
	})
	require.NoError(t, err)
	if !byName {
		return documented
	}
	for i, column := range documented {
		name, ok := columns[column.Name].(map[string]any)["name"].(string)
		require.True(t, ok, "column %s has no name", column.Name)
		documented[i].Name = name
	}
	return documented
}
