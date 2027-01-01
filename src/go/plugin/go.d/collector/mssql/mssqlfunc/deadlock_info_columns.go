// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/deadlock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	deadlockColParent = "Parent"
	deadlockColRowID  = "Row ID"
)

// deadlockColumns are in display order: visible columns first.
var deadlockColumns = func() []valueColumn[*deadlockRow] {
	type column = valueColumn[*deadlockRow]
	session := func(value func(*deadlock.Session) any) func(*deadlockRow) any {
		return func(r *deadlockRow) any {
			if r.session == nil {
				return nil
			}
			return value(r.session)
		}
	}
	withPattern := func(value func(*deadlockRow) any) func(*deadlockRow) any {
		return func(r *deadlockRow) any {
			if r.deadlock == nil || r.deadlock.patternID == "" {
				return nil
			}
			return value(r)
		}
	}
	name := textColumnMeta("Deadlock", "A deadlock with its sessions, or a notice about the list")
	name.Sticky, name.Wrap = true, true
	name.TreeParent = deadlockColParent
	role := textColumnMeta(
		"Role",
		"SQL Server ended the statement of a victim and rolled its transaction back. A survivor continued.",
	)
	role.Visualization = funcapi.FieldVisualPill

	visible := []column{
		{
			ColumnMeta: name,
			value:      func(r *deadlockRow) any { return r.name },
		},
		{
			ColumnMeta: timeColumnMeta("Time", "When SQL Server found the deadlock, by the clock of the server"),
			value:      func(r *deadlockRow) any { return optionalTime(r.at) },
		},
		{
			ColumnMeta: role,
			value: session(func(s *deadlock.Session) any {
				if s.Victim {
					return "Victim"
				}
				return "Survivor"
			}),
		},
		{
			ColumnMeta: textColumnMeta("Application", "Application name from the connection string"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Application) }),
		},
		{
			ColumnMeta: textColumnMeta("Host", "Name of the client computer, as the client reports it"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Host) }),
		},
		{
			ColumnMeta: textColumnMeta("Login", "SQL Server login of the session"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Login) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Database",
				"Recorded database name, Database ID N if only the ID is known, or empty",
			),
			value: session(func(s *deadlock.Session) any { return optional(s.Database) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Procedure",
				"The stored procedure, function or trigger with the line of the statement. Empty for a query that the "+
					"client sent.",
			),
			value: session(func(s *deadlock.Session) any { return optional(statementName(s.Statement)) }),
		},
		{
			ColumnMeta: queryColumnMeta(
				"Query",
				"The waiting statement. If the stack or batch cannot identify it, only the captured Batch is shown. "+
					"SQL Server does not identify which earlier statement took a lock.",
			),
			value: func(r *deadlockRow) any {
				if r.session == nil {
					return optional(r.notice)
				}
				return optional(strmutil.TruncateText(r.session.Statement.Text, maxQueryTextLength))
			},
		},
		{
			ColumnMeta: textColumnMeta("Held", "Locks that the session held and others waited for"),
			value:      session(func(s *deadlock.Session) any { return optional(lockNames(s.Held)) }),
		},
		{
			ColumnMeta: textColumnMeta("Waited For", "Locks that the session waited for"),
			value:      session(func(s *deadlock.Session) any { return optional(lockNames(s.Waited)) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Blocked By",
				"Sessions of the deadlock that held what this one waited for. One that is ahead in queue asked for the "+
					"same lock earlier and still waited for it: a request waits behind an earlier one that conflicts with it.",
			),
			value: session(func(s *deadlock.Session) any {
				var names []string
				for _, id := range s.BlockedBy {
					names = append(names, strconv.Itoa(id))
				}
				for _, id := range s.QueuedBehind {
					names = append(names, strconv.Itoa(id)+" (ahead in queue)")
				}
				return optional(strings.Join(names, ", "))
			}),
		},
		{
			ColumnMeta: durationColumnMeta(
				"Wait Time",
				"How long the session had waited when SQL Server found the deadlock",
			),
			value: session(func(s *deadlock.Session) any { return s.Wait.Milliseconds() }),
		},
		{
			ColumnMeta: countColumnMeta(
				"Same Pattern",
				"Deadlocks with the same queries and waits in this timeframe, including this one. "+
					"Empty if any waiting statement is unidentified.",
			),
			value: withPattern(func(r *deadlockRow) any { return r.repeats }),
		},
	}
	for i := range visible {
		visible[i].Visible = true
	}

	logUsed := countColumnMeta(
		"Log Used",
		"Transaction log of the session in bytes. SQL Server prefers a victim with little.",
	)
	logUsed.Units = "bytes"
	return append(
		visible,
		column{
			ColumnMeta: queryColumnMeta(
				"Batch",
				"The last batch that the client sent. SQL Server records only its beginning.",
			),
			value: session(func(s *deadlock.Session) any {
				return optional(strmutil.TruncateText(s.Batch, maxQueryTextLength))
			}),
		},
		column{
			ColumnMeta: textColumnMeta("Isolation Level", "Transaction isolation level of the session"),
			value:      session(func(s *deadlock.Session) any { return optional(s.IsolationLevel) }),
		},
		column{
			ColumnMeta: textColumnMeta("Transaction", "Name of the transaction"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Transaction) }),
		},
		column{
			ColumnMeta: countColumnMeta("Open Transactions", "Transactions that the session had open"),
			value:      session(func(s *deadlock.Session) any { return s.OpenTransactions }),
		},
		column{
			ColumnMeta: logUsed,
			value:      session(func(s *deadlock.Session) any { return s.LogUsed }),
		},
		column{
			ColumnMeta: countColumnMeta(
				"Deadlock Priority",
				"DEADLOCK_PRIORITY of the session: SQL Server chooses the victim with the lowest value first",
			),
			value: session(func(s *deadlock.Session) any { return s.Priority }),
		},
		column{
			ColumnMeta: textColumnMeta(
				"Pattern",
				"Identifies the queries and waits. Empty if any waiting statement is unidentified.",
			),
			value: withPattern(func(r *deadlockRow) any { return r.deadlock.patternID }),
		},
		column{
			ColumnMeta: textColumnMeta(deadlockColParent, "Row ID of the deadlock"),
			value:      func(r *deadlockRow) any { return optional(r.parent) },
		},
		column{
			ColumnMeta: keyColumnMeta(deadlockColRowID, "Time and number of the deadlock, and the session"),
			value:      func(r *deadlockRow) any { return r.id },
		},
	)
}()

// deadlockPatternColumns are in display order.
var deadlockPatternColumns = func() []valueColumn[*deadlockPatternRow] {
	type column = valueColumn[*deadlockPatternRow]
	pattern := func(value func(*deadlockPattern) any) func(*deadlockPatternRow) any {
		return func(r *deadlockPatternRow) any {
			if r.pattern == nil {
				return nil
			}
			return value(r.pattern)
		}
	}
	queries := textColumnMeta(
		"Queries",
		"The waiting statements and what each waited for. A question mark replaces each literal. "+
			"Double-quoted text stays because it can be a name.",
	)
	queries.Wrap, queries.FullWidth, queries.Sticky = true, true, true

	columns := []column{
		{
			ColumnMeta: queries,
			value: func(r *deadlockPatternRow) any {
				if r.pattern == nil {
					return r.notice
				}
				return r.pattern.text()
			},
		},
		{
			ColumnMeta: countColumnMeta("Deadlocks", "Deadlocks in the timeframe with these queries and objects"),
			value:      pattern(func(p *deadlockPattern) any { return p.deadlocks }),
		},
		{
			ColumnMeta: countColumnMeta("Victims", "Sessions chosen as deadlock victims"),
			value:      pattern(func(p *deadlockPattern) any { return p.victims }),
		},
		{
			ColumnMeta: timeColumnMeta("First", "The first of these deadlocks in the timeframe"),
			value: func(r *deadlockPatternRow) any {
				if r.pattern == nil {
					return optionalTime(r.at)
				}
				return optionalTime(r.pattern.first)
			},
		},
		{
			ColumnMeta: timeColumnMeta("Last", "The last of these deadlocks in the timeframe"),
			value:      pattern(func(p *deadlockPattern) any { return optionalTime(p.last) }),
		},
		{
			ColumnMeta: textColumnMeta("Objects", "Tables and other objects that the sessions waited for"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.objects()) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Databases",
				"Recorded database names or Database ID N when the name is missing",
			),
			value: pattern(func(p *deadlockPattern) any { return optional(p.databases.String()) }),
		},
		{
			ColumnMeta: textColumnMeta("Applications", "Applications of all sessions"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.applications.String()) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Victim Applications",
				"Applications of the sessions chosen as deadlock victims",
			),
			value: pattern(func(p *deadlockPattern) any { return optional(p.victimApplications.String()) }),
		},
		{
			ColumnMeta: keyColumnMeta(
				"Pattern",
				"Identifies these queries and objects. The list of deadlocks has the same value.",
			),
			value: func(r *deadlockPatternRow) any { return r.id },
		},
	}
	for i := range columns {
		columns[i].Visible = true
	}
	return columns
}()
