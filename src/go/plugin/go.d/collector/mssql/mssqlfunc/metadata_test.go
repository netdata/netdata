// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The integration page documents every Function with the parameters and columns that the code declares. It has the
// columns of all server versions, so it is compared with the definitions and not with the response of one server. It
// leaves out the columns that only carry the links and the color of a row.
func TestMetadata_DocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	query := func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta }
	rowID := collecttest.MetadataFunctionColumn{
		Name:       "Row ID",
		Type:       "string",
		Visibility: "hidden",
	}
	columns := map[string][]collecttest.MetadataFunctionColumn{
		topQueriesMethodID:   append(pageColumns(t, queryColumns, query), rowID),
		queryHistoryMethodID: append(pageColumns(t, queryHistoryColumns, query), rowID),
		queryPlanMethodID: pageColumns(t, queryPlanColumns, func(c queryPlanColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}),
		planHistoryMethodID: pageColumns(t, planHistoryColumns, func(c planHistoryColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}),
		runningQueriesMethodID: pageColumns(t, runningQueriesColumns, func(c runningQueriesColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}),
		deadlockInfoMethodID:    pageColumns(t, deadlockColumns, valueColumnMeta),
		errorInfoMethodID:       pageColumns(t, errorInfoColumns, valueColumnMeta),
		blockingHistoryMethodID: pageColumns(t, blockingHistoryColumns, valueColumnMeta),
	}
	// These Functions have more than one table. The page lists a column of several once.
	addTable := func(method string, table []collecttest.MetadataFunctionColumn) {
		for _, column := range table {
			listed := func(c collecttest.MetadataFunctionColumn) bool { return c.Name == column.Name }
			if !slices.ContainsFunc(columns[method], listed) {
				columns[method] = append(columns[method], column)
			}
		}
	}
	addTable(deadlockInfoMethodID, pageColumns(t, deadlockPatternColumns, valueColumnMeta))
	for _, view := range queryWaitsViews {
		addTable(queryWaitsMethodID, pageColumns(t, queryWaitsColumns(view), valueColumnMeta))
	}
	for _, view := range blockersViews[1:] {
		addTable(blockingHistoryMethodID, pageColumns(t, blockerGroupColumns(view), valueColumnMeta))
	}

	check := func(methods []funcapi.FunctionConfig, jobSelectable bool) {
		var documented []collecttest.MetadataFunction
		var implemented []collecttest.ImplementedFunction
		for _, method := range methods {
			function := collecttest.ImplementedFunction{
				ID:             method.ID,
				PublicName:     funcapi.FunctionName("mssql", method),
				Parameters:     slices.Clone(method.RequiredParams),
				AcceptedParams: method.AcceptedParams,
				Columns:        columns[method.ID],
				RawRequest:     method.ID == sessionHistoryMethodID, // its columns are fields of the journal
			}
			if !jobSelectable {
				function.AcceptedParams = append(slices.Clone(function.AcceptedParams), paramServer)
			}
			switch method.ID { // a response has them, after the server
			case queryWaitsMethodID:
				function.Parameters = queryWaitsParams(nil, nil)
			case blockingHistoryMethodID:
				function.Parameters = blockingHistoryParams(nil)
			}
			for i, param := range function.Parameters {
				if param.ID == paramSort && (method.ID == topQueriesMethodID || method.ID == queryHistoryMethodID) {
					// The page describes these choices in words, because they depend on the server.
					function.Parameters[i].Options = nil
				}
			}
			implemented = append(implemented, function)
			for _, f := range module.Functions {
				if f.ID == method.ID {
					documented = append(documented, f)
				}
			}
		}
		assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(documented, implemented, jobSelectable))
	}
	check(Methods(), true)
	check(HistoryMethods(nil), false)

	assert.Len(t, module.Functions, len(Methods())+len(HistoryMethods(nil)), "Functions on the page")

	i := slices.IndexFunc(module.Functions, func(f collecttest.MetadataFunction) bool {
		return f.ID == sessionHistoryMethodID
	})
	require.GreaterOrEqual(t, i, 0)
	var fields []string
	for _, column := range module.Functions[i].Columns {
		fields = append(fields, column.Name)
	}
	assert.ElementsMatch(t, slices.Collect(maps.Values(sessionHistoryFieldNames)), fields)
}

func valueColumnMeta[T any](c valueColumn[T]) funcapi.ColumnMeta { return c.ColumnMeta }

// pageColumns returns the columns as the page documents them.
func pageColumns[C any](
	t *testing.T,
	columns []C,
	meta func(C) funcapi.ColumnMeta,
) []collecttest.MetadataFunctionColumn {
	t.Helper()
	documented, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{
		Columns: funcapi.Columns(columns, meta).BuildColumns(),
	})
	require.NoError(t, err)
	return documented
}
