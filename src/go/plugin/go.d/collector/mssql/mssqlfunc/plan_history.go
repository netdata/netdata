// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	planHistoryMethodID = "plan-history"
	planHistoryHelp     = "Queries that started to use another execution plan in the selected timeframe, from Query Store. " +
		"Last Change uses the first recorded completion with the new plan. For a return within one interval, " +
		"it uses the completion that shows the plan returned. Earlier runs may be missing. " +
		"Before and after are averages per run over the whole time that each plan was in use, also outside the timeframe. " +
		"Extra Time compares the runs with the new plan to the average before the change. " +
		"Note says when runs could not be counted. " +
		"Another plan is not always the reason: compare the rows per run, too. " +
		"WARNING: Query text may contain unmasked literals (potential PII)."

	planHistoryMixedNote = "The query went back and forth between these plans within one Query Store interval. " +
		"Query Store does not record the order of the runs, so the runs of the plan that came back are not counted there."

	// planHistoryDefaultRange applies to a request without `after`.
	planHistoryDefaultRange = 24 * time.Hour

	planHistoryExtraTime    = "Extra Time"
	planHistoryLastChange   = "Last Change"
	planHistoryPlan         = "Plan"
	planHistoryPreviousPlan = "Previous Plan"

	planHistoryPreviousPlanID = "previousPlanId" // like planIDColumn
)

type planHistoryColumn struct {
	funcapi.ColumnMeta
	sortLabel string // not empty for a choice of the sort selector
	value     func(c planChange) any
}

func (c planHistoryColumn) IsSortOption() bool  { return c.sortLabel != "" }
func (c planHistoryColumn) SortLabel() string   { return c.sortLabel }
func (c planHistoryColumn) IsDefaultSort() bool { return c.Name == planHistoryExtraTime }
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
		func(c planChange) any { return c.last },
	)
	last.Type = funcapi.FieldTypeTimestamp
	last.Transform = funcapi.FieldTransformDatetime
	last.sortLabel = "Most recent plan changes"
	query := text("Query", "Query text", true, func(c planChange) any { return c.query })
	query.Transform = funcapi.FieldTransformSQL
	query.Sticky = true
	query.FullWidth = true
	extra := duration(
		planHistoryExtraTime,
		"How much longer all runs with the new plan took than the same number of runs with the previous plan. "+
			"Negative when the new plan is faster.",
		true,
		func(c planChange) any { return nullable(c.extra) },
	)
	extra.sortLabel = "Queries that lost the most time after a plan change"
	extra.Summary = funcapi.FieldSummarySum

	const before, after = " per run with the previous plan", " per run with the new plan"
	plan := text(
		planHistoryPlan,
		"Operators of the new plan",
		false,
		func(c planChange) any { return emptyAsNil(c.new.text) },
	)
	previous := text(
		planHistoryPreviousPlan,
		"Operators of the previous plan",
		false,
		func(c planChange) any { return emptyAsNil(c.old.text) },
	)
	for _, col := range []*planHistoryColumn{&plan, &previous} {
		col.Filter = funcapi.FieldFilterNone
		col.Sortable = false
		col.FullWidth = true
	}

	return []planHistoryColumn{
		last,
		query,
		text("Database", "Database of the query", true, func(c planChange) any { return c.database.name }),
		text(
			"Procedure",
			"Procedure, function or trigger that contains the query",
			true,
			func(c planChange) any { return emptyAsNil(c.procedure) },
		),
		extra,
		duration(
			"Avg Duration Before",
			"Average duration"+before,
			true,
			func(c planChange) any { return nullable(c.old.duration) },
		),
		duration(
			"Avg Duration After",
			"Average duration"+after,
			true,
			func(c planChange) any { return nullable(c.new.duration) },
		),
		duration(
			"Avg CPU Before",
			"Average CPU time"+before,
			true,
			func(c planChange) any { return nullable(c.old.cpu) },
		),
		duration(
			"Avg CPU After",
			"Average CPU time"+after,
			true,
			func(c planChange) any { return nullable(c.new.cpu) },
		),
		average(
			"Avg Reads Before",
			"Average logical reads (8 KB pages)"+before,
			true,
			func(c planChange) any { return nullable(c.old.reads) },
		),
		average(
			"Avg Reads After",
			"Average logical reads (8 KB pages)"+after,
			true,
			func(c planChange) any { return nullable(c.new.reads) },
		),
		average("Avg Rows Before", "Average rows"+before, true, func(c planChange) any { return nullable(c.old.rows) }),
		average("Avg Rows After", "Average rows"+after, true, func(c planChange) any { return nullable(c.new.rows) }),
		number("Runs Before", "Runs with the previous plan", true, func(c planChange) any { return c.old.runs }),
		number("Runs After", "Runs with the new plan", true, func(c planChange) any { return c.new.runs }),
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
				if !c.mixed {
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
		previous,
		plan,
	}
}()

func nullable(value sql.Null[float64]) any {
	if !value.Valid {
		return nil
	}
	return value.V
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
		Name:           "Plan History",
		UpdateEvery:    60,
		Help:           planHistoryHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(planHistoryColumns)},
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
	sortParam := funcapi.BuildSortParam(planHistoryColumns)
	var query planHistoryQuery
	if !req.Info {
		var err error
		if query, err = parsePlanHistoryQuery(req, time.Now()); err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
	}
	timeout := r.cfg.planHistoryTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		store, err := newQueryStoreReader(queryCtx, r.queryStore)
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, planHistoryMethodID, timeout, err)
		}
		if req.Info {
			return &funcapi.FunctionResponse{
				Status:         200,
				RequiredParams: []funcapi.ParamConfig{sortParam},
			}
		}
		reader := &planHistoryReader{
			queryStoreReader: store,
		}
		changes, err := reader.read(queryCtx, query, r.cfg.planHistoryLimit())
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, planHistoryMethodID, timeout, err)
		}
		if err := reader.addTexts(queryCtx, changes); err != nil {
			r.log.Debugf("plan-history: some plans cannot be compared: %v", err)
		}
		return f.response(store, changes, sortParam)
	})
}

func parsePlanHistoryQuery(req funcapi.RawMethodRequest, now time.Time) (planHistoryQuery, error) {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return planHistoryQuery{}, err
	}
	sort, err := params.String(paramSort)
	if err != nil {
		return planHistoryQuery{}, err
	}
	switch sort {
	case "", planHistoryExtraTime, planHistoryLastChange:
	default:
		return planHistoryQuery{}, fmt.Errorf("cannot sort by %q", sort)
	}
	after, before, err := requestedTimeRange(params, now, planHistoryDefaultRange)
	if err != nil {
		return planHistoryQuery{}, err
	}
	return planHistoryQuery{
		sort:   sort,
		after:  after,
		before: before,
	}, nil
}

func (f *funcPlanHistory) response(
	store *queryStoreReader,
	changes []planChange,
	sortParam funcapi.ParamConfig,
) *funcapi.FunctionResponse {
	cs := funcapi.Columns(planHistoryColumns, func(c planHistoryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	columns := cs.BuildColumns()
	columns[planHistoryPlan].(map[string]any)["compare_with"] = planHistoryPreviousPlan
	addRowColumns(columns, cs.Len())
	columns[statementIDColumn] = linkColumn(cs.Len()+2, "Statement ID")
	columns[planIDColumn] = linkColumn(cs.Len()+3, "Plan ID")
	columns[planHistoryPreviousPlanID] = linkColumn(cs.Len()+4, "Previous Plan ID")

	data := make([][]any, 0, len(store.missing)+len(changes))
	for i, notice := range store.missing.texts() {
		row := make([]any, len(planHistoryColumns), len(planHistoryColumns)+5)
		for j, col := range planHistoryColumns {
			if col.Name == "Query" {
				row[j] = notice
			}
		}
		data = append(data, append(row, rowSeverity("warning"), fmt.Sprintf("warning:%d", i), noStatementID, nil, nil))
	}
	for _, c := range changes {
		row := make([]any, 0, len(planHistoryColumns)+5)
		for _, col := range planHistoryColumns {
			row = append(row, col.value(c))
		}
		statement := queryStoreStatement{
			database: c.database.name,
			queryID:  c.queryID,
		}
		id := fmt.Sprintf("change:%s:%d:%s:%s", c.database.name, c.queryID, c.old.shape, c.new.shape)
		data = append(data, append(
			row,
			rowSeverity("normal"),
			id,
			statement.optionID(),
			strconv.FormatInt(c.new.planID, 10),
			strconv.FormatInt(c.old.planID, 10),
		))
	}

	links := f.router.queryPlanLink("Query Plan", "Show the new plan of this query", planIDColumn)
	links = append(links, f.router.queryPlanLink(
		"Previous Query Plan",
		"Show the plan that this query used before",
		planHistoryPreviousPlanID,
	)...)
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              strings.TrimSpace(planHistoryHelp + "\n\n" + store.offText()),
		Columns:           columns,
		Data:              data,
		DefaultSortColumn: planHistoryExtraTime,
		RequiredParams:    []funcapi.ParamConfig{sortParam},
		RowLinks:          links,
	}
}
