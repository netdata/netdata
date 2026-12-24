// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	planHistoryMethodID = "plan-history"
	planHistoryName     = "Plan History"
	planHistoryFunction = "mssql:" + planHistoryMethodID
	planHistoryHelp     = "Queries that started to use another execution plan in the selected timeframe, from Query Store. " +
		"Last Change uses the first recorded completion with the new plan. When the query used that plan before, " +
		"it uses the completion that shows the plan returned. " +
		"Overlapping first runs can put plans in the wrong order. Query Store may lack the start times needed to detect a return. " +
		"Before and after are averages per run over the whole time that each plan was in use, also outside the timeframe. " +
		"Extra CPU, Extra Time and Extra Reads compare the runs with the new plan to the average before the change. " +
		"Extra Time includes waiting, for example for a lock. " +
		"Note says when runs could not be counted. " +
		"Another plan is not always the reason: compare the rows per run, too. " +
		queryTextWarning

	planHistoryUnchanged = "Query Store shows no plan change of this query in the selected timeframe."

	planHistoryMixedNote = "At least one plan returned within a Query Store interval. " +
		"Runs of a returning plan in that interval are excluded because Query Store cannot split them across uses."

	// planHistoryDefaultRange applies to a request without `after`.
	planHistoryDefaultRange = 24 * time.Hour

	planHistoryExtraCPU   = "Extra CPU"
	planHistoryLastChange = "Last Change"
	planHistoryExtraTime  = "Extra Time"
	planHistoryExtraReads = "Extra Reads"

	planHistoryAllQueries = "all" // the choice of the query selector that is not a query

	planHistoryPreviousPlanID = "previousPlanId" // like planIDColumn
)

type planHistoryColumn struct {
	funcapi.ColumnMeta
	sortChoice bool
	value      func(c planChange) any
}

func (c planHistoryColumn) IsSortOption() bool  { return c.sortChoice }
func (c planHistoryColumn) SortLabel() string   { return c.Name }
func (c planHistoryColumn) IsDefaultSort() bool { return c.Name == planHistoryExtraCPU }
func (c planHistoryColumn) ColumnName() string  { return c.Name }
func (c planHistoryColumn) SortColumn() string  { return "" }

// planHistoryColumns are the columns of a response. Their names are the headers in the dashboard.
var planHistoryColumns = func() []planHistoryColumn {
	text := func(name, tooltip string, visible bool, value func(c planChange) any) planHistoryColumn {
		return planHistoryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name,
				Tooltip:   tooltip,
				Type:      funcapi.FieldTypeString,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Sortable:  true,
				Visible:   visible,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterMultiselect,
			},
			value: value,
		}
	}
	number := func(name, tooltip string, visible bool, value func(c planChange) any) planHistoryColumn {
		return planHistoryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name,
				Tooltip:   tooltip,
				Type:      funcapi.FieldTypeInteger,
				Transform: funcapi.FieldTransformNumber,
				Sort:      funcapi.FieldSortDescending,
				Sortable:  true,
				Visible:   visible,
				Summary:   funcapi.FieldSummaryMax,
				Filter:    funcapi.FieldFilterRange,
			},
			value: value,
		}
	}
	average := func(name, tooltip string, visible bool, value func(c planChange) any) planHistoryColumn {
		col := number(name, tooltip, visible, value)
		col.Type = funcapi.FieldTypeFloat
		col.DecimalPoints = 1
		return col
	}
	duration := func(name, tooltip string, visible bool, value func(c planChange) any) planHistoryColumn {
		col := number(name, tooltip, visible, value)
		col.Type = funcapi.FieldTypeDuration
		col.Units = "milliseconds"
		col.DecimalPoints = 2
		col.Transform = funcapi.FieldTransformDuration
		return col
	}

	last := number(
		planHistoryLastChange,
		"When a completed run last showed a change to the new plan",
		true,
		func(c planChange) any { return c.last.UnixMilli() },
	)
	last.Type = funcapi.FieldTypeTimestamp
	last.Transform = funcapi.FieldTransformDatetime
	last.sortChoice = true
	query := text("Query", "Query text", true, func(c planChange) any { return c.query.display() })
	query.Transform = funcapi.FieldTransformSQL
	query.Sticky = true
	query.FullWidth = true
	extra := func(col planHistoryColumn) planHistoryColumn {
		col.sortChoice = true
		col.Summary = funcapi.FieldSummarySum
		return col
	}

	const before, after = " per run with the previous plan", " per run with the new plan"

	return []planHistoryColumn{
		query,
		extra(duration(
			planHistoryExtraCPU,
			"How much more CPU time all runs with the new plan used than the same number of runs with the previous plan. "+
				"Negative when the new plan uses less.",
			true,
			func(c planChange) any { return nullable(c.extraCPU()) },
		)),
		duration(
			"CPU Before",
			"Average CPU time"+before,
			true,
			func(c planChange) any { return c.old.average(c.old.cpu) },
		),
		duration(
			"CPU After",
			"Average CPU time"+after,
			true,
			func(c planChange) any { return c.new.average(c.new.cpu) },
		),
		last,
		extra(duration(
			planHistoryExtraTime,
			"How much longer all runs with the new plan took than the same number of runs with the previous plan. "+
				"Negative when the new plan is faster.",
			true,
			func(c planChange) any { return nullable(c.extraTime()) },
		)),
		duration(
			"Duration Before",
			"Average duration"+before,
			true,
			func(c planChange) any { return c.old.average(c.old.duration) },
		),
		duration(
			"Duration After",
			"Average duration"+after,
			true,
			func(c planChange) any { return c.new.average(c.new.duration) },
		),
		number("Runs Before", "Runs with the previous plan", true, func(c planChange) any { return c.old.runs }),
		number("Runs After", "Runs with the new plan", true, func(c planChange) any { return c.new.runs }),
		text("Database", "Database of the query", true, func(c planChange) any { return c.database }),
		text(
			"Procedure",
			"Procedure, function or trigger that contains the query",
			true,
			func(c planChange) any { return emptyAsNil(c.procedure) },
		),
		extra(number(
			planHistoryExtraReads,
			"How many more 8 KB pages all runs with the new plan read from memory than the same number of runs with the "+
				"previous plan. Negative when the new plan reads less.",
			true,
			func(c planChange) any {
				reads := c.extraReads()
				if !reads.Valid {
					return nil
				}
				return int64(math.Round(reads.V))
			},
		)),
		average(
			"Reads Before",
			"Average logical reads (8 KB pages)"+before,
			true,
			func(c planChange) any { return c.old.average(c.old.reads) },
		),
		average(
			"Reads After",
			"Average logical reads (8 KB pages)"+after,
			true,
			func(c planChange) any { return c.new.average(c.new.reads) },
		),
		average(
			"Rows Before",
			"Average rows"+before,
			true,
			func(c planChange) any { return c.old.average(c.old.rows) },
		),
		average("Rows After", "Average rows"+after, true, func(c planChange) any { return c.new.average(c.new.rows) }),
		number(
			"Changes",
			"How often the query changed from the previous to the new plan in the timeframe",
			true,
			func(c planChange) any { return c.changes },
		),
		text(
			"Note",
			"Why runs are left out of the averages",
			true,
			func(c planChange) any {
				if !c.mixed() {
					return nil
				}
				return planHistoryMixedNote
			},
		),
		text("Query Hash", "Query hash", false, func(c planChange) any { return c.hash }),
		number("Query ID", "Query ID in Query Store", false, func(c planChange) any { return c.queryID }),
		text(
			"Previous Plan Hash",
			"Query plan hash of the previous plan",
			false,
			func(c planChange) any { return c.old.shape },
		),
		text("Plan Hash", "Query plan hash of the new plan", false, func(c planChange) any { return c.new.shape }),
		number(
			"Previous Plan ID",
			"Plan ID of the previous plan in Query Store",
			false,
			func(c planChange) any { return c.old.planID },
		),
		number(
			"Plan ID",
			"Plan ID of the new plan in Query Store",
			false,
			func(c planChange) any { return c.new.planID },
		),
	}
}()

func nullable(value sql.Null[float64]) any {
	if !value.Valid {
		return nil
	}
	return value.V
}

// average returns the average per run of one of the totals. There is none without runs.
func (t planTotals) average(total float64) any {
	if t.runs == 0 {
		return nil
	}
	return total / float64(t.runs)
}

func emptyAsNil(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func planHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             planHistoryMethodID,
		Name:           planHistoryName,
		UpdateEvery:    60,
		Help:           planHistoryHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
		RequiredParams: planHistoryParams(planHistoryAllOption(true)),
	}
}

func planHistoryParams(queries ...funcapi.ParamOption) []funcapi.ParamConfig {
	return []funcapi.ParamConfig{
		funcapi.BuildSortParam(planHistoryColumns),
		{
			ID:              paramStatement,
			Name:            "Query",
			Help:            "The queries of the table. A row of Query History opens its query here, also when its plan did not change.",
			Selection:       funcapi.ParamSelect,
			Options:         queries,
			UniqueView:      true,
			DependsOn:       []string{funcapi.JobParamID},
			UnsetOnNotFound: true,
			AcceptsUnlisted: true,
		},
	}
}

func planHistoryAllOption(selected bool) funcapi.ParamOption {
	return funcapi.ParamOption{
		ID:      planHistoryAllQueries,
		Name:    "All queries",
		Default: selected,
	}
}

// planHistoryOptions returns the choices of the query selector. Queries of different procedures can have the same text.
// A choice stands for all of them, see queryStoreStatement.
func planHistoryOptions(changes []planChange) []funcapi.ParamOption {
	type statement struct {
		database, hash string
		text           planQueryText
	}
	seen := make(map[statement]bool)
	options := []funcapi.ParamOption{
		planHistoryAllOption(true),
	}
	for _, c := range changes {
		key := statement{c.database, c.hash, c.query}
		if !seen[key] {
			seen[key] = true
			options = append(options, planHistoryOption(c.statement(), c.query))
		}
	}
	return options
}

func planHistoryOption(statement queryStoreStatement, text planQueryText) funcapi.ParamOption {
	return funcapi.ParamOption{
		ID:   statement.optionID(),
		Name: statementLabel(text.display(), statement.database, 0, 0, 0),
	}
}

// funcPlanHistory lists the queries that changed their plan in a requested time range.
type funcPlanHistory struct {
	router *router
}

func newFuncPlanHistory(r *router) *funcPlanHistory {
	return &funcPlanHistory{
		router: r,
	}
}

var _ funcapi.RawMethodHandler = (*funcPlanHistory)(nil)

// MethodParams and Handle serve structured requests only; HandleRaw answers for this method.
func (f *funcPlanHistory) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcPlanHistory) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (f *funcPlanHistory) Cleanup(context.Context) {}

func (f *funcPlanHistory) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.PlanHistory.Disabled {
		return funcapi.UnavailableResponse("plan-history function has been disabled in configuration")
	}
	var query planHistoryQuery
	if !req.Info {
		var err error
		if query, err = parsePlanHistoryQuery(req, time.Now(), r.cfg.planHistoryLimit()); err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
	}
	timeout := r.cfg.planHistoryTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		store, err := newQueryStoreReader(queryCtx, r.queryStore, planHistoryName)
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, timeout, err)
		}
		if req.Info {
			return &funcapi.FunctionResponse{
				Status:         200,
				RequiredParams: planHistoryParams(planHistoryAllOption(true)),
			}
		}
		reader := &planHistoryReader{
			queryStoreReader: store,
			query:            query,
		}
		response, err := f.respond(queryCtx, reader)
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, timeout, err)
		}
		return response
	})
}

func parsePlanHistoryQuery(req funcapi.RawMethodRequest, now time.Time, limit int) (planHistoryQuery, error) {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return planHistoryQuery{}, err
	}
	sort, err := params.String(paramSort)
	if err != nil {
		return planHistoryQuery{}, err
	}
	if sort != "" && !slices.ContainsFunc(planHistoryColumns, func(c planHistoryColumn) bool {
		return c.sortChoice && c.Name == sort
	}) {
		return planHistoryQuery{}, fmt.Errorf("cannot sort by %q", sort)
	}
	selected, err := params.String(paramStatement)
	if err != nil {
		return planHistoryQuery{}, err
	}
	var statement *queryStoreStatement
	if selected != planHistoryAllQueries {
		if statement, err = requestedStatement(selected); err != nil {
			return planHistoryQuery{}, err
		}
	}
	after, before, err := requestedTimeRange(params, now, planHistoryDefaultRange)
	if err != nil {
		return planHistoryQuery{}, err
	}
	return planHistoryQuery{
		sort:      sort,
		statement: statement,
		after:     after,
		before:    before,
		limit:     limit,
	}, nil
}

func (f *funcPlanHistory) respond(ctx context.Context, reader *planHistoryReader) (*funcapi.FunctionResponse, error) {
	changes, err := reader.read(ctx)
	if err != nil {
		return nil, err
	}
	response, options := f.response(changes, reader.missing.texts()), planHistoryOptions(changes)
	if selected := reader.query.statement; selected != nil {
		var text planQueryText
		if len(changes) > 0 {
			text = changes[0].query
		} else {
			if text, err = reader.statementText(ctx); err != nil {
				return nil, err
			}
			response.Data = [][]any{planHistoryMessageRow(planHistoryUnchanged, "notice", "unchanged")}
		}
		option := planHistoryOption(*selected, text)
		option.Default = true
		options = []funcapi.ParamOption{planHistoryAllOption(false), option}
	}
	response.Help = strings.TrimSpace(planHistoryHelp + "\n\n" + reader.offText())
	response.RequiredParams = planHistoryParams(options...)
	return response, nil
}

// planHistoryMessageRow returns a row that has a message instead of a query.
func planHistoryMessageRow(message, severity, rowID string) []any {
	row := make([]any, len(planHistoryColumns), len(planHistoryColumns)+5)
	for i, col := range planHistoryColumns {
		if col.Name == "Query" {
			row[i] = message
		}
	}
	return append(row, rowSeverity(severity), rowID, noStatementID, nil, nil)
}

func (f *funcPlanHistory) response(changes []planChange, warnings []string) *funcapi.FunctionResponse {
	cs := funcapi.Columns(planHistoryColumns, func(c planHistoryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	columns := cs.BuildColumns()
	addRowColumns(columns, cs.Len())
	columns[statementIDColumn] = linkColumn(cs.Len()+2, "Statement ID")
	columns[planIDColumn] = linkColumn(cs.Len()+3, "Plan ID")
	columns[planHistoryPreviousPlanID] = linkColumn(cs.Len()+4, "Previous Plan ID")

	data := make([][]any, 0, len(warnings)+len(changes))
	for i, warning := range warnings {
		data = append(data, planHistoryMessageRow(warning, "warning", fmt.Sprintf("warning:%d", i)))
	}
	for _, c := range changes {
		row := make([]any, 0, len(planHistoryColumns)+5)
		for _, col := range planHistoryColumns {
			row = append(row, col.value(c))
		}
		id := fmt.Sprintf("change:%s:%d:%s:%s", c.database, c.queryID, c.old.shape, c.new.shape)
		data = append(data, append(
			row,
			rowSeverity("normal"),
			id,
			c.statement().optionID(),
			strconv.FormatInt(c.new.planID, 10),
			strconv.FormatInt(c.old.planID, 10),
		))
	}

	var links []funcapi.RowLink
	if len(changes) > 0 {
		links = append(
			f.router.queryPlanLink("Query Plan", "Show the new plan of this query", planIDColumn),
			f.router.queryPlanLink(
				"Previous Query Plan",
				"Show the plan that this query used before",
				planHistoryPreviousPlanID,
			)...,
		)
	}
	// Without a DefaultSortColumn the dashboard keeps this order. It would put the warnings last, and it does not know
	// the choice of the sort selector.
	return &funcapi.FunctionResponse{
		Status:   200,
		Columns:  columns,
		Data:     data,
		RowLinks: links,
	}
}
