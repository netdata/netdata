// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"bytes"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Live Data section of the integration page documents every Function the collector registers, with the
// parameters and columns the code declares. Top Queries and Running Queries return the columns that the server
// version and statistics view offer, and the page documents all of them, so the page is compared with the full column
// definitions instead of one server's response. Query Plan columns are documented by their keys, which the table shows
// as headers; Top Queries and Running Queries columns by their name fields; Plan History columns by the names the
// dashboard shows for the journal fields.
func TestMetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	tables := map[string]map[string]any{
		topQueriesMethodID:     topQueriesColumnSet(topQueriesColumns).BuildColumns(),
		runningQueriesMethodID: runningQueriesColumnSet(runningQueriesColumns).BuildColumns(),
		queryPlanMethodID: funcapi.Columns(planColumns, func(c planColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}).BuildColumns(),
	}
	var jobFunctions []collecttest.ImplementedFunction
	for _, method := range Methods() {
		function := collecttest.ImplementedFunction{
			ID:         method.ID,
			PublicName: funcapi.FunctionName("postgres", method),
			Parameters: slices.Clone(method.RequiredParams),
			Columns:    pageColumns(t, tables[method.ID], method.ID != queryPlanMethodID),
		}
		for i, param := range function.Parameters {
			switch param.ID {
			case paramSort:
				// The sort options are the sortable columns the server offers; the page describes them in the
				// parameter's description instead of listing them.
				function.Parameters[i].Options = nil
			case paramPlan:
				// The page lists the plan choices offered before a statement is chosen.
				function.Parameters[i].Options = (&queryPlanRequest{}).planOptions()
			}
		}
		jobFunctions = append(jobFunctions, function)
	}
	history := PlanHistoryFunctionConfig(nil)
	historyFunction := collecttest.ImplementedFunction{
		ID:         history.ID,
		PublicName: funcapi.FunctionName("postgres", history),
		RawRequest: true, // a logs Function: its columns are the journal fields, checked below
	}

	var documentedJob, documentedHistory []collecttest.MetadataFunction
	for _, function := range module.Functions {
		if function.ID == history.ID {
			documentedHistory = append(documentedHistory, function)
		} else {
			documentedJob = append(documentedJob, function)
		}
	}
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(documentedJob, jobFunctions, true))
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(documentedHistory,
		[]collecttest.ImplementedFunction{historyFunction}, false))

	if assert.Len(t, documentedHistory, 1) {
		var documented, shown []string
		for _, column := range documentedHistory[0].Columns {
			documented = append(documented, column.Name)
		}
		for _, field := range planEventFields(t) {
			name, ok := planHistoryFieldNames[field]
			assert.True(t, ok, "journal field %s has no display name", field)
			shown = append(shown, name)
		}
		assert.ElementsMatch(t, shown, documented, "Plan History columns")
	}
}

// pageColumns returns the columns of a table response as the page documents them: key, or name field with byName,
// type, unit and visibility, in index order.
func pageColumns(t *testing.T, columns map[string]any, byName bool) []collecttest.MetadataFunctionColumn {
	t.Helper()
	require.NotEmpty(t, columns)
	documented, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{Status: 200, Columns: columns})
	require.NoError(t, err)
	if !byName {
		return documented
	}
	for i, column := range documented {
		header, ok := columns[column.Name].(map[string]any)["name"].(string)
		require.True(t, ok, "column %s has no header", column.Name)
		documented[i].Name = header
	}
	return documented
}

// planEventFields returns the journal fields of a plan history event that has every optional field, without the
// journal's PRIORITY.
func planEventFields(t *testing.T) []string {
	t.Helper()
	var fields eventjournal.Fields
	require.NoError(t, PlanEventEncoder{}.Encode(&PlanEvent{
		Time:                time.Unix(1, 0),
		Job:                 "job",
		Database:            "db",
		User:                "user",
		QueryID:             1,
		Event:               PlanEventChanged,
		Source:              "source",
		Fingerprint:         "f2",
		PreviousFingerprint: "f1",
		EnginePlanID:        "2",
		Plan:                "Seq Scan on t",
		PreviousPlan:        "Index Scan using t_pkey on t",
		Statement:           "SELECT 1",
		StatementID:         "WzFd",
		HasStats:            true,
		Calls:               1,
		TotalTime:           1,
		Message:             "message",
	}, &fields))
	var names []string
	for _, payload := range fields.Payloads() {
		name, _, ok := bytes.Cut(payload, []byte("="))
		require.True(t, ok, "payload %q", payload)
		if string(name) != "PRIORITY" {
			names = append(names, string(name))
		}
	}
	return names
}
