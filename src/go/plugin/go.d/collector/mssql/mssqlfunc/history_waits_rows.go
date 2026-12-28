// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// queryWaitsGapLimit is the highest number of rows that name a single time without samples.
const queryWaitsGapLimit = 10

// waitRow is a row of the table: a group, the rest of the time, or a note.
type waitRow struct {
	id, name string
	group    *waitGroup // nil for a row that is not about a single group
	line     *waitLine  // nil when no time is known
	// totalOnly is true when nothing but the total is known about the time.
	totalOnly bool
	share     float64

	mainWait        string
	mainQuery       string
	mainApplication string
	mainBlocker     string
	seenIn          string
	note            string
	severity        string
}

func (l *waitLine) mainQuery() *sessionhistory.QueryID {
	if ranked := l.queries.ranked(sessionhistory.QueryID.Compare); len(ranked) > 0 {
		return &ranked[0]
	}
	return nil
}

// rows returns the groups with the most time, then the time that has no row of its own, so that the shares add up.
func (r *queryWaitsReport) rows() []*waitRow {
	rows := make([]*waitRow, 0, len(r.listed)+2)
	add := func(row *waitRow) {
		if row.line != nil && r.total > 0 {
			row.share = float64(row.line.total) / float64(r.total)
		}
		row.severity = cmp.Or(row.severity, severityNormal)
		rows = append(rows, row)
	}
	for _, line := range r.listed {
		add(r.groupRow(line))
	}
	if r.other != nil {
		note := fmt.Sprintf("All %s after the %d with the most time.", r.view.many, len(r.listed))
		if r.dropped != nil {
			note += fmt.Sprintf(
				" There were more than %d different ones, so a row above can miss time that is counted here.",
				queryWaitsGroupLimit,
			)
		}
		add(&waitRow{
			id:   otherWaitsID,
			name: otherWaitsName,
			line: r.other,
			note: note,
		})
	}
	if r.request.nothing || r.notStored.total == 0 {
		return rows
	}
	row := &waitRow{
		id:       notStoredWaitsID,
		name:     notStoredWaitsName,
		severity: severityNotice,
	}
	why := fmt.Sprintf("A sample keeps at most %d of its sessions, and the oldest rows are deleted first.",
		maxSampleSessions)
	if r.filtered() {
		row.note = fmt.Sprintf(
			"Sessions with %s in total are not stored, so nobody knows whether they match the filter. %s",
			r.notStored.total.Round(time.Second),
			why,
		)
	} else {
		row.line, row.totalOnly = r.notStored, true
		row.seenIn = r.seenIn(r.notStored)
		row.note = "Sessions whose queries and waits are not stored. " + why
	}
	add(row)
	return rows
}

func (r *queryWaitsReport) groupRow(line *waitLine) *waitRow {
	row := &waitRow{
		id:     r.groupID(line.group),
		name:   cmp.Or(line.group.value, unknownWaitValue),
		group:  &line.group,
		line:   line,
		seenIn: r.seenIn(line),
	}
	if r.view.id == queryWaitsByQuery {
		row.name = r.queryText(line.group.query)
		if line.group.query.Hash != "" && r.texts[line.group.query] == "" {
			row.note = "The text of this query is not stored."
		}
	} else if main := line.mainQuery(); main != nil {
		row.mainQuery = r.queryText(*main)
	}
	if ranked := line.waitTypes.ranked(strings.Compare); len(ranked) > 0 {
		row.mainWait = ranked[0]
	}
	if ranked := line.applications.ranked(strings.Compare); len(ranked) > 0 {
		row.mainApplication = ranked[0]
	}
	if ranked := line.blockers.ranked(compareBlockingRoots); len(ranked) > 0 {
		row.mainBlocker = "Session " + ranked[0].Session
		if ranked[0].Application != "" {
			row.mainBlocker += " (" + ranked[0].Application + ")"
		}
	}
	return row
}

func (r *queryWaitsReport) seenIn(line *waitLine) string {
	return fmt.Sprintf("%d of %d samples", line.samples, len(r.samples))
}

// unsampledWaitRows returns the longest times without samples, in order of time, and one row for the rest.
func unsampledWaitRows(parts []sessionhistory.Unsampled) []*waitRow {
	const layout = "2006-01-02 15:04:05"
	var rest []sessionhistory.Unsampled
	if len(parts) > queryWaitsGapLimit {
		parts = slices.Clone(parts)
		slices.SortStableFunc(parts, func(a, b sessionhistory.Unsampled) int {
			return cmp.Compare(b.To.Sub(b.From), a.To.Sub(a.From))
		})
		parts, rest = parts[:queryWaitsGapLimit], parts[queryWaitsGapLimit:]
		slices.SortStableFunc(parts, func(a, b sessionhistory.Unsampled) int { return a.From.Compare(b.From) })
	}
	rows := make([]*waitRow, 0, len(parts)+1)
	add := func(id, note string) {
		rows = append(rows, &waitRow{
			id:       "unsampled " + id,
			name:     "Not recorded",
			note:     note,
			severity: severityWarning,
		})
	}
	for _, part := range parts {
		note := fmt.Sprintf("No samples from %s to %s UTC. %s.",
			part.From.UTC().Format(layout), part.To.UTC().Format(layout), part.Text)
		if part.Reported {
			note += " Blocking History has the lock waits that SQL Server reported for this time."
		}
		add(part.From.UTC().Format(time.RFC3339Nano), note)
	}
	if len(rest) > 0 {
		var total time.Duration
		for _, part := range rest {
			total += part.To.Sub(part.From)
		}
		add("rest", fmt.Sprintf("%d shorter times without samples, %s in total.", len(rest), total.Round(time.Second)))
	}
	return rows
}

// Columns that only row links use, after queryWaitsColumns. The dashboard does not show them.
const (
	waitsViewColumn  = "waitsView"
	waitsQueryColumn = "waitsQuery"
)

// waitsOfQueryLink opens this Function for one query. It keeps the application filter.
var waitsOfQueryLink = funcapi.RowLink{
	Name:     "Waits of This Query",
	Help:     "Show what this query waited for over time",
	Function: queryWaitsFunction,
	Selections: []funcapi.RowLinkSelection{
		{
			Param:     paramServer,
			Selection: paramServer,
		},
		{
			Param:  paramQueryWaitsView,
			Column: waitsViewColumn,
		},
		{
			Param:  paramQueryWaitsQuery,
			Column: waitsQueryColumn,
		},
		{
			Param:     paramQueryWaitsApplication,
			Selection: paramQueryWaitsApplication,
		},
	},
}

var allBlockersLink = funcapi.RowLink{
	Name:     "Blockers in This Timeframe",
	Help:     "Show in Blocking History which sessions blocked others, for all queries",
	Function: "mssql:" + blockingHistoryMethodID,
	Selections: []funcapi.RowLinkSelection{
		{
			Param:     paramServer,
			Selection: paramServer,
		},
	},
}

// waitSessionFields are the fields of Session History that select the sessions of a row.
var waitSessionFields = []string{
	sessionhistory.FieldQueryHash,
	sessionhistory.FieldCommand,
	sessionhistory.FieldDatabase,
	sessionhistory.FieldApplication,
	sessionhistory.FieldHost,
	sessionhistory.FieldLogin,
}

func waitSessionColumn(field string) string { return "sessions:" + field }

// addQueryWaitsLinks adds the columns that the row links read, and returns the links.
func addQueryWaitsLinks(
	columns map[string]any,
	data [][]any,
	request queryWaitsRequest,
	result *queryWaitsResult,
) []funcapi.RowLink {
	rows := result.rows
	if len(rows) == 0 {
		return nil
	}
	var links []funcapi.RowLink
	add := func(name, description string, value func(*waitRow) any) {
		columns[name] = linkColumn(len(columns), description)
		for i, row := range rows {
			data[i] = append(data[i], value(row))
		}
	}

	if request.view.id == queryWaitsByQuery {
		add(waitsViewColumn, "View of the waits of the query", func(*waitRow) any { return queryWaitsByCategory })
		add(waitsQueryColumn, "Query of the row", func(row *waitRow) any {
			if row.group == nil {
				return queryWaitsNoQuery
			}
			return row.id
		})
		links = append(links, waitsOfQueryLink)
	}

	// Session History cannot select what a request did, only the wait type that is stored in its row. So a row about a
	// wait has the link only when a query is selected, and it opens all sessions of the query.
	if request.view.id == queryWaitsByQuery || request.view.field != "" || request.filter.query != nil {
		sessions := funcapi.RowLink{
			Name:     "Sessions",
			Help:     "Show the sessions of this query or value in Session History, sample by sample",
			Function: sessionHistoryFunction,
			Selections: []funcapi.RowLinkSelection{
				{
					Param:     paramServer,
					Selection: paramServer,
				},
			},
		}
		if request.view.id != queryWaitsByQuery && request.view.field == "" {
			sessions.Help = "Show all sessions of the selected query in Session History, sample by sample"
		}
		selected := make([]map[string]string, len(rows))
		for i, row := range rows {
			selected[i] = request.sessionsOf(row, result.sampled)
		}
		for _, field := range waitSessionFields {
			column := waitSessionColumn(field)
			columns[column] = linkColumn(len(columns), sessionHistoryFieldNames[field]+" of the sessions")
			for i := range rows {
				data[i] = append(data[i], optional(selected[i][field]))
			}
			sessions.Selections = append(sessions.Selections, funcapi.RowLinkSelection{
				Param:  field,
				Column: column,
			})
		}
		links = append(links, sessions)
	}
	return append(links, allBlockersLink)
}

// sessionsOf returns the values of the fields that select the sessions of a row in Session History. An empty value
// cannot be selected there, and without it the link would open other sessions too. So the link selects none when any of
// the values is empty, or when they do not identify the query.
func (r queryWaitsRequest) sessionsOf(row *waitRow, sampled *sessionhistory.SampledTime) map[string]string {
	none := map[string]string{
		sessionhistory.FieldQueryHash: queryWaitsNoQuery,
	}
	if row.group == nil {
		return none
	}
	fields := make(map[string]string)
	query := r.filter.query
	if r.view.id == queryWaitsByQuery {
		query = &row.group.query
	}
	if query != nil {
		fields[sessionhistory.FieldDatabase] = query.Database
		if query.Hash != "" {
			fields[sessionhistory.FieldQueryHash] = query.Hash
		} else {
			fields[sessionhistory.FieldCommand] = query.Command
			if sampled.CommandHasHash(*query) {
				return none
			}
		}
	}
	if r.filter.application != nil {
		fields[sessionhistory.FieldApplication] = *r.filter.application
	}
	if r.view.field != "" {
		fields[r.view.field] = row.group.value
	}
	for _, value := range fields {
		if value == "" {
			return none
		}
	}
	return fields
}

// queryWaitsColumns are in display order: visible columns first. A small screen has room for the first ones only, so
// those tell what the sessions waited for, and who blocked them.
func queryWaitsColumns(view *queryWaitsView) []valueColumn[*waitRow] {
	column := func(meta funcapi.ColumnMeta, visible bool, value func(*waitRow) any) valueColumn[*waitRow] {
		meta.Visible = visible
		return valueColumn[*waitRow]{
			ColumnMeta: meta,
			value:      value,
		}
	}
	spent := func(name, tooltip string, visible bool, activities ...waitcategory.Activity) valueColumn[*waitRow] {
		meta := durationColumnMeta(name, tooltip)
		meta.Summary = funcapi.FieldSummarySum
		return column(meta, visible, func(row *waitRow) any {
			if row.line == nil || row.totalOnly {
				return nil
			}
			var total time.Duration
			for _, activity := range activities {
				total += row.line.byActivity[activity]
			}
			return total.Milliseconds()
		})
	}

	var name valueColumn[*waitRow]
	if view.id == queryWaitsByQuery {
		name = column(queryColumnMeta(view.name, view.help), true, func(row *waitRow) any { return row.name })
	} else {
		name = column(textColumnMeta(view.name, view.help), true, func(row *waitRow) any { return row.name })
	}
	name.Sticky = true

	total := durationColumnMeta(
		"Total Time",
		"Time that sessions ran or waited, added up: 5 sessions for 1 minute are 5 minutes. An estimate from 10-second samples.",
	)
	total.Summary = funcapi.FieldSummarySum
	columns := []valueColumn[*waitRow]{
		name,
		column(total, true, func(row *waitRow) any {
			if row.line == nil {
				return nil
			}
			return row.line.total.Milliseconds()
		}),
	}
	if view.id != queryWaitsByWaitType {
		columns = append(columns, column(
			textColumnMeta("Main Wait", "Wait type with the most time, or CPU"),
			true,
			func(row *waitRow) any { return optional(row.mainWait) },
		))
	}
	columns = append(columns, column(
		textColumnMeta(
			"Main Blocker",
			"The root blocker that the sessions waited for the longest. Session numbers are reused.",
		),
		true,
		func(row *waitRow) any { return optional(row.mainBlocker) },
	))
	if view.id == queryWaitsByQuery {
		columns = append(columns, column(
			textColumnMeta("Database", "Database that the sessions used when they ran the query"),
			true,
			func(row *waitRow) any {
				if row.group == nil {
					return nil
				}
				return optional(row.group.query.Database)
			},
		))
	}
	share := countColumnMeta("Share", "Part of the total time of all rows")
	share.Type, share.Units, share.DecimalPoints = funcapi.FieldTypeFloat, "%", 1
	share.Summary = funcapi.FieldSummarySum
	columns = append(columns,
		column(share, true, func(row *waitRow) any {
			if row.line == nil {
				return nil
			}
			return 100 * row.share
		}),
		spent("Lock", "Waited for a lock that another session holds", true, waitcategory.ActivityLock),
		spent("CPU", "Ran, or waited for a CPU", true, waitcategory.ActivityCPU),
		spent(
			"Disk",
			"Waited for a disk: to read data pages, to write the transaction log, or for other files",
			true,
			waitcategory.ActivityBufferIO, waitcategory.ActivityTransactionLogIO, waitcategory.ActivityOtherDiskIO,
		),
		spent(
			"Other",
			"Waited for something else. The columns for each of these waits are hidden.",
			true,
			waitcategory.ActivityNetworkIO, waitcategory.ActivityLatch, waitcategory.ActivityBufferLatch,
			waitcategory.ActivityMemory, waitcategory.ActivityPreemptive, waitcategory.ActivityReplication,
			waitcategory.ActivityParallelism, waitcategory.ActivityOther,
		),
	)
	if view.id == queryWaitsByQuery {
		columns = append(columns, column(
			textColumnMeta("Main Application", "Application with the most time in this query"),
			true,
			func(row *waitRow) any { return optional(row.mainApplication) },
		))
	} else {
		columns = append(columns, column(
			queryColumnMeta("Main Query", "Query with the most time in this row"),
			true,
			func(row *waitRow) any { return optional(row.mainQuery) },
		))
	}
	seenIn := textColumnMeta(
		"Seen In",
		"Samples that have such a session. The fewer they are, the less exact is the time.",
	)
	seenIn.Sortable, seenIn.Filter = false, funcapi.FieldFilterNone // a text with numbers
	note := textColumnMeta("Note", "Time without samples, and time that is not in a row of its own")
	note.Wrap = true
	columns = append(
		columns,
		column(seenIn, true, func(row *waitRow) any { return optional(row.seenIn) }),
		column(note, true, func(row *waitRow) any { return optional(row.note) }),

		spent("Buffer IO", "Waited to read data pages from disk", false, waitcategory.ActivityBufferIO),
		spent(
			"Tran Log IO",
			"Waited for the transaction log to be written",
			false,
			waitcategory.ActivityTransactionLogIO,
		),
		spent("Other Disk IO", "Waited for other files, such as backups", false, waitcategory.ActivityOtherDiskIO),
		spent("Network IO", "Waited for the client to take the result, or for another server", false,
			waitcategory.ActivityNetworkIO),
		spent("Latch", "Waited for an internal lock of SQL Server", false, waitcategory.ActivityLatch),
		spent("Buffer Latch", "Waited for a data page in memory that another session uses", false,
			waitcategory.ActivityBufferLatch),
		spent("Memory", "Waited for memory", false, waitcategory.ActivityMemory),
		spent("Preemptive", "Waited for a call to the operating system", false, waitcategory.ActivityPreemptive),
		spent("Replication", "Waited for replication or an availability group", false,
			waitcategory.ActivityReplication),
		spent("Parallelism", "Workers of a parallel query waited for each other", false,
			waitcategory.ActivityParallelism),
		spent("Other Waits", "All waits without a column", false, waitcategory.ActivityOther),
	)
	if view.id == queryWaitsByQuery {
		columns = append(columns, column(
			textColumnMeta("Query Hash", "Query hash. Queries that differ only in values have the same one."),
			false,
			func(row *waitRow) any {
				if row.group == nil {
					return nil
				}
				return optional(row.group.query.Hash)
			},
		))
	}
	return append(columns, column(
		keyColumnMeta("Row ID", "What the row is about, also the ID of its bars in the chart"),
		false,
		func(row *waitRow) any { return row.id },
	))
}
