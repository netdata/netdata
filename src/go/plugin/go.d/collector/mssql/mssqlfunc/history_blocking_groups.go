// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// blockerGroup is what all blockers with the same application, host or login did, or those of one kind that are not
// sessions. Every sample stands for its whole interval, because a block that a sample found also stands for those that no
// sample found. That is right for the sum of many blocks, but not for a single one, see blockerLine.
type blockerGroup struct {
	id          string
	first, last time.Time

	blockedTime     time.Duration   // of all sessions that waited
	byBar           []time.Duration // the same
	blockedSessions int             // in the sample with the most
	blockingTime    time.Duration
	longestWait     time.Duration
	waitedFor       waitCategories
	samples         int

	blockers blockerLines
	queries  tally[string] // of blockers that are sessions
	// idleQueries has the keys of queries that an idle blocker ran last. It can have some that queries dropped.
	idleQueries map[string]bool
	older       bool // has rows without FieldRootBlocker

	lastSample        string // ID of the one added last
	lastSampleBlocked int
}

type blockerGroups struct {
	view   *blockersView
	bars   timeBars
	groups map[string]*blockerGroup
}

func newBlockerGroups(view *blockersView, bars timeBars) *blockerGroups {
	return &blockerGroups{
		view:   view,
		bars:   bars,
		groups: make(map[string]*blockerGroup),
	}
}

// add takes the rows of a sample one after the other, and the samples in any order.
func (b *blockerGroups) add(row *sessionhistory.StoredSession, selected time.Duration) {
	id := blockerGroupID(row, b.view.value(&row.Session))
	group, ok := b.groups[id]
	if !ok {
		group = &blockerGroup{
			id:       id,
			first:    row.Time,
			last:     row.Time,
			byBar:    make([]time.Duration, b.bars.count),
			blockers: make(blockerLines),

			waitedFor: make(waitCategories),
		}
		b.groups[id] = group
	}
	group.add(row, selected, b.bars.split(row.Time.Add(-selected), row.Time))
}

func (g *blockerGroup) add(row *sessionhistory.StoredSession, selected time.Duration, bars []barTime) {
	if row.Sample.ID != g.lastSample {
		g.lastSample, g.lastSampleBlocked = row.Sample.ID, 0
		g.samples++
		g.blockingTime += selected
	}
	blocked := row.Session.BlockedSessions
	if row.Head != sessionhistory.HeadSession {
		// All heads of this type repeat the same distinct waiter count.
		blocked = row.GroupBlockedSessions - g.lastSampleBlocked
	}
	g.lastSampleBlocked += blocked
	g.blockedSessions = max(g.blockedSessions, g.lastSampleBlocked)
	g.blockedTime += time.Duration(blocked) * selected
	for _, part := range bars {
		g.byBar[part.bar] += time.Duration(blocked) * part.time
	}
	g.longestWait = max(g.longestWait, row.LongestWait)
	g.waitedFor.addStored(row.WaitedFor)
	g.first, g.last = earlier(g.first, row.Time), later(g.last, row.Time)
	g.older = g.older || row.RootBlocker == ""
	g.blockers.add(row, selected)
	if row.Head == sessionhistory.HeadSession && row.Query != "" {
		g.queries.add(row.Query, time.Duration(blocked)*selected, g.samples, mainValueLimit, strings.Compare)
		if row.Session.Idle() {
			g.addIdleQuery(row.Query)
		}
	}
}

// addIdleQuery takes a query that was just added to queries. To stay within the same limit, it forgets those that are no
// longer there and so cannot be the main one.
func (g *blockerGroup) addIdleQuery(query string) {
	if !g.idleQueries[query] && len(g.idleQueries) == mainValueLimit {
		maps.DeleteFunc(g.idleQueries, func(known string, _ bool) bool {
			_, ok := g.queries.times[known]
			return !ok
		})
	}
	if g.idleQueries == nil {
		g.idleQueries = make(map[string]bool)
	}
	g.idleQueries[query] = true
}

// mainQuery returns the query of the blockers that caused the most waiting, if it is known.
func (g *blockerGroup) mainQuery() string {
	if ranked := g.queries.ranked(strings.Compare); len(ranked) > 0 {
		return ranked[0]
	}
	return ""
}

// note explains the main query of idle blockers, and why the time of the group is not the one that the view by blocker
// shows. The timeframe ends at end.
func (g *blockerGroup) note(end time.Time, mainQuery string) string {
	var notes []string
	if g.idleQueries[mainQuery] {
		notes = append(notes, "For idle blockers, Main Query is the last one that they ran, which may not be the one "+
			"that took the locks")
	}
	var blockers time.Duration
	single := 0
	for _, line := range g.blockers {
		if len(line.samples) == 1 {
			single++
		}
		line.addUp(end)
		blockers += line.blockedTime
	}
	if g.samples == 1 {
		notes = append(notes, "Seen in a single sample, so the time is a rough estimate")
	}
	if g.blockedTime > blockers+blockers/10 {
		precision := time.Second
		if blockers < time.Second {
			precision = time.Millisecond
		}
		less := fmt.Sprintf("Its blockers add up to only %s", blockers.Round(precision))
		if g.samples > 1 {
			less += fmt.Sprintf(": %d of %d were in a single sample. "+
				"This total also stands for blocks that no sample found", single, len(g.blockers))
		}
		notes = append(notes, less)
	}
	if len(g.blockers) > blockingHistoryLimit {
		notes = append(notes, fmt.Sprintf("The view by blocker lists only the first %d", blockingHistoryLimit))
	}
	if g.older && !g.named() {
		notes = append(notes, olderRowsNote)
	}
	return strings.Join(notes, ". ")
}

// named reports whether the group is about sessions. Their rows have the application, host and login of the blocker in all
// versions, so their link does not need FieldRootBlocker.
func (g *blockerGroup) named() bool { return strings.HasPrefix(g.id, "=") }

// blockerGroupReport turns the time that was added up into rows and bars.
type blockerGroupReport struct {
	view     *blockersView
	bars     timeBars
	end      time.Time
	samples  int
	recorded []time.Duration

	listed     []*blockerGroup // have a row each
	total      time.Duration
	other      time.Duration // of the groups without a row
	otherByBar []time.Duration
}

func (b *blockerGroups) report(end time.Time, samples []sessionhistory.SampledPart) *blockerGroupReport {
	r := &blockerGroupReport{
		view:       b.view,
		bars:       b.bars,
		end:        end,
		samples:    len(samples),
		recorded:   b.bars.recorded(samples),
		otherByBar: make([]time.Duration, b.bars.count),
	}
	groups := slices.SortedFunc(maps.Values(b.groups), func(a, b *blockerGroup) int {
		return cmp.Or(cmp.Compare(b.blockedTime, a.blockedTime), strings.Compare(a.id, b.id))
	})
	for i, group := range groups {
		r.total += group.blockedTime
		if i < groupRows {
			r.listed = append(r.listed, group)
			continue
		}
		r.other += group.blockedTime
		for bar, d := range group.byBar {
			r.otherByBar[bar] += d
		}
	}
	return r
}

// blockerGroupRow is a row of the table: a group, the rest of the time, or an unsampledRow.
type blockerGroupRow struct {
	id, name    string
	group       *blockerGroup // nil for a row that is not about a single group
	first, last time.Time

	blockedTime time.Duration // zero when it is not known
	share       float64
	mainQuery   string
	seenIn      string
	note        string
	gaps        string
	severity    string
}

func unsampledGroupRows(unsampled []unsampledRow) []*blockerGroupRow {
	var rows []*blockerGroupRow
	for _, row := range unsampled {
		rows = append(rows, &blockerGroupRow{
			id:       row.id,
			name:     row.name,
			first:    row.first,
			last:     row.last,
			note:     row.note,
			gaps:     row.gaps,
			severity: severityWarning,
		})
	}
	return rows
}

// rows returns the groups that caused the most waiting, then the rest of the time, so that the shares add up.
func (r *blockerGroupReport) rows() []*blockerGroupRow {
	rows := make([]*blockerGroupRow, 0, len(r.listed)+1)
	add := func(row *blockerGroupRow) {
		row.share = float64(row.blockedTime) / float64(r.total)
		row.severity = severityNormal
		rows = append(rows, row)
	}
	for _, group := range r.listed {
		mainQuery := group.mainQuery()
		add(&blockerGroupRow{
			id:          group.id,
			name:        blockerGroupName(group.id),
			group:       group,
			first:       group.first,
			last:        group.last,
			blockedTime: group.blockedTime,
			mainQuery:   mainQuery,
			seenIn:      fmt.Sprintf("%d of %d samples", group.samples, r.samples),
			note:        group.note(r.end, mainQuery),
		})
	}
	if r.other > 0 {
		add(&blockerGroupRow{
			id:          otherRowID,
			name:        otherRowName,
			blockedTime: r.other,
			note:        fmt.Sprintf("All %s after the %d that caused the most waiting", r.view.many, len(r.listed)),
		})
	}
	return rows
}

// chart has the average number of sessions that waited in each bar.
func (r *blockerGroupReport) chart() *funcapi.TimeChart {
	rows := make([]sessionTime, 0, len(r.listed)+1)
	for _, group := range r.listed {
		rows = append(rows, sessionTime{
			id:    group.id,
			name:  blockerGroupName(group.id),
			byBar: group.byBar,
		})
	}
	if r.other > 0 {
		rows = append(rows, sessionTime{
			id:    otherRowID,
			name:  otherRowName,
			byBar: r.otherByBar,
		})
	}
	return r.bars.chart(
		r.view.id,
		r.view.name,
		"Average number of blocked sessions",
		averageSessions(rows, r.recorded),
	)
}

// blockersApplicationColumn is a column that only a row link uses, after blockerGroupColumns.
const blockersApplicationColumn = "blockersApplication"

// blockersOfApplicationLink opens this Function for the blockers of one application.
var blockersOfApplicationLink = funcapi.RowLink{
	Name:     "Blockers",
	Help:     "Show the single blockers of this application",
	Function: blockingHistoryFunction,
	Selections: []funcapi.RowLinkSelection{
		{
			Param:     paramServer,
			Selection: paramServer,
		},
		{
			Param:  paramBlockingView,
			Column: blockersViewColumn,
		},
		{
			Param:  paramBlockingApplication,
			Column: blockersApplicationColumn,
		},
	},
}

// blockedSessionFields are the fields of Session History that select the sessions that waited for the blockers of a row.
var blockedSessionFields = []string{
	sessionhistory.FieldRootBlocker,
	sessionhistory.FieldRootApplication,
	sessionhistory.FieldRootHost,
	sessionhistory.FieldRootLogin,
}

// addBlockingLinks adds the columns that the row links read, and returns the links. The rows have these IDs.
func addBlockingLinks(columns map[string]any, data [][]any, request blockingRequest, ids []string) []funcapi.RowLink {
	if len(ids) == 0 {
		return nil
	}
	var links []funcapi.RowLink
	if request.view.id == blockingByApplication {
		addLinkColumn(
			columns,
			data,
			blockersViewColumn,
			"View of the blockers",
			func(int) any { return blockingByBlocker },
		)
		addLinkColumn(columns, data, blockersApplicationColumn, "Application of the row", func(row int) any {
			if blockerGroupName(ids[row]) == "" {
				return filterNone
			}
			return ids[row]
		})
		links = append(links, blockersOfApplicationLink)
	}
	selected := make([]map[string]string, len(ids))
	for i, id := range ids {
		selected[i] = request.blockedSessionsOf(id)
	}
	return append(links, addSessionsLink(
		columns,
		data,
		"Blocked Sessions",
		"Show in Session History which sessions waited, with their applications, hosts and logins",
		blockedSessionFields,
		selected,
	))
}

// blockedSessionsOf returns the values of the fields that select the sessions of a row in Session History. The IDs
// of an unsampledRow and of the rest are no root blockers, so they select nothing.
func (r blockingRequest) blockedSessionsOf(id string) map[string]string {
	application, oneApplication := strings.CutPrefix(r.application, "=")
	value, named := strings.CutPrefix(id, "=")
	if r.view.value == nil || !named {
		fields := map[string]string{
			sessionhistory.FieldRootBlocker: id,
		}
		// The name of a SQL Server Agent job can change during a block. A blocker without a name needs no more than its ID.
		if application != "" && oneApplication {
			fields[sessionhistory.FieldRootApplication] = application
		}
		return fields
	}
	fields := map[string]string{
		r.view.field: value,
	}
	if oneApplication {
		fields[sessionhistory.FieldRootApplication] = application
	}
	for _, value := range fields {
		if value == "" { // It is not stored, and without it the link would open other sessions too.
			return map[string]string{
				sessionhistory.FieldRootBlocker: filterNone,
			}
		}
	}
	return fields
}

// blockerGroupColumns are in display order: visible columns first.
func blockerGroupColumns(view *blockersView) []valueColumn[*blockerGroupRow] {
	column := func(meta funcapi.ColumnMeta, value func(*blockerGroupRow) any) valueColumn[*blockerGroupRow] {
		return valueColumn[*blockerGroupRow]{
			ColumnMeta: meta,
			value:      value,
		}
	}
	group := func(value func(*blockerGroup) any) func(*blockerGroupRow) any {
		return func(row *blockerGroupRow) any {
			if row.group == nil {
				return nil
			}
			return value(row.group)
		}
	}
	total := durationColumnMeta(
		"Total Wait",
		"Time that sessions waited because of these blockers, added up: 5 sessions that wait for 1 minute are 5 minutes. "+
			"An estimate: each sample counts for the time since the sample before it, about 10 seconds.",
	)
	total.Summary = funcapi.FieldSummarySum
	share := countColumnMeta("Share", "Part of the total wait of all rows")
	share.Type, share.Units, share.DecimalPoints = funcapi.FieldTypeFloat, "%", 1
	share.Summary = funcapi.FieldSummarySum
	seenIn := textColumnMeta(
		"Seen In",
		"Samples in which sessions waited for one of these blockers. The fewer they are, the less exact are the times. "+
			"Reports of SQL Server count as samples too.",
	)
	seenIn.Sortable, seenIn.Filter = false, funcapi.FieldFilterNone // a text with numbers
	note := noteColumnMeta("Whether Main Query is only the last one of idle blockers. Also gaps in sampling, missing " +
		"blockers, and why the single blockers add up to less.")

	visible := []valueColumn[*blockerGroupRow]{
		column(textColumnMeta(view.name, view.help), func(row *blockerGroupRow) any { return row.name }),
		column(total, func(row *blockerGroupRow) any {
			if row.blockedTime == 0 {
				return nil
			}
			return row.blockedTime.Milliseconds()
		}),
		column(share, func(row *blockerGroupRow) any {
			if row.blockedTime == 0 {
				return nil
			}
			return 100 * row.share
		}),
		column(
			countColumnMeta(
				"Blockers",
				"Number of rows in the view by blocker. Each login of a session counts, so a connection pool can have many.",
			),
			group(func(g *blockerGroup) any {
				if !g.named() {
					return nil
				}
				return len(g.blockers)
			}),
		),
		column(
			countColumnMeta("Most Blocked", "Highest number of sessions that waited for these blockers at one time"),
			group(func(g *blockerGroup) any { return g.blockedSessions }),
		),
		column(waitedForColumnMeta(), group(func(g *blockerGroup) any { return optional(g.waitedFor.String()) })),
		column(
			durationColumnMeta(
				"Longest Wait",
				"How long the longest single wait had lasted when Netdata saw it. It can have gone on until the next sample.",
			),
			group(func(g *blockerGroup) any { return g.longestWait.Milliseconds() }),
		),
		column(
			queryColumnMeta(
				"Main Query",
				"What the blockers ran while they caused the most waiting. It may not be the statement that took the lock. "+
					"Statements with other values in the text count as other queries.",
			),
			func(row *blockerGroupRow) any { return optional(row.mainQuery) },
		),
		column(note, func(row *blockerGroupRow) any { return optional(row.note) }),
		column(seenIn, func(row *blockerGroupRow) any { return optional(row.seenIn) }),
		column(
			timeColumnMeta("First Seen", "First sample in the timeframe in which these blockers blocked others"),
			func(row *blockerGroupRow) any { return optionalTime(row.first) },
		),
		column(
			timeColumnMeta("Last Seen", "Last sample in the timeframe in which these blockers blocked others"),
			func(row *blockerGroupRow) any { return optionalTime(row.last) },
		),
	}
	visible[0].Sticky = true
	for i := range visible {
		visible[i].Visible = true
	}
	return append(
		visible,
		column(
			durationColumnMeta(
				"Blocking Time",
				"Time that at least one of these blockers blocked others, estimated like Total Wait",
			),
			group(func(g *blockerGroup) any { return g.blockingTime.Milliseconds() }),
		),
		column(
			gapsColumnMeta("without samples or with missing blockers"),
			func(row *blockerGroupRow) any { return optional(row.gaps) },
		),
		column(
			keyColumnMeta(blockerIDColumn, "What the row is about. The data for a chart has the same ID."),
			func(row *blockerGroupRow) any { return row.id },
		),
	)
}
