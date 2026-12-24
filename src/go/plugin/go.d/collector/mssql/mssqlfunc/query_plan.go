// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
)

const (
	queryPlanMethodID = "query-plan"
	queryPlanFunction = "mssql:" + queryPlanMethodID
	queryPlanHelp     = "The execution plans of a query that Query Store recorded, one row per operator. " +
		"Costs and rows of operators are estimates from when SQL Server compiled the plan. " +
		"WARNING: Query text may contain unmasked literals (potential PII)."

	paramStatement = "statement"
	paramPlan      = "plan"
	queryPlanAuto  = "auto" // the plan with the most total time; the other choices are plan IDs

	// queryPlanListTime limits the search for the choices of the selector when the plan to show is already read.
	queryPlanListTime = 5 * time.Second

	queryPlanLabelLength = 160
)

func queryPlanFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryPlanMethodID,
		Name:           "Query Plan",
		UpdateEvery:    300, // a plan seldom changes
		Help:           queryPlanHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		RequiredParams: queryPlanParams(nil, planOptions(nil, 0)),
	}
}

func queryPlanParams(statements, plans []funcapi.ParamOption) []funcapi.ParamConfig {
	return []funcapi.ParamConfig{
		{
			ID:   paramStatement,
			Name: "Query",
			Help: fmt.Sprintf("The %d queries with the most total time in Query Store. A row of Query History, "+
				"Top Queries or Plan History opens its query here, also when it is not in this list.", queryPlanStatements),
			Selection:       funcapi.ParamSelect,
			Options:         statements,
			UniqueView:      true,
			DependsOn:       []string{funcapi.JobParamID},
			UnsetOnNotFound: true,
			AcceptsUnlisted: true,
		},
		{
			ID:   paramPlan,
			Name: "Plan",
			Help: "The plans that SQL Server used for this query, the one with the most total time first. " +
				"Plans with the same operators are one choice.",
			Selection:       funcapi.ParamSelect,
			Options:         plans,
			UniqueView:      true,
			DependsOn:       []string{paramStatement},
			UnsetOnNotFound: true,
			AcceptsUnlisted: true,
		},
	}
}

// funcQueryPlan shows a plan of one query.
type funcQueryPlan struct {
	router *router
}

func newFuncQueryPlan(r *router) *funcQueryPlan {
	return &funcQueryPlan{
		router: r,
	}
}

var _ funcapi.RawMethodHandler = (*funcQueryPlan)(nil)

// MethodParams and Handle serve structured requests only; HandleRaw answers for this method.
func (f *funcQueryPlan) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcQueryPlan) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (f *funcQueryPlan) Cleanup(context.Context) {}

func (f *funcQueryPlan) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.QueryPlan.Disabled {
		return funcapi.UnavailableResponse("query-plan function has been disabled in configuration")
	}
	var request queryPlanRequest
	if !req.Info {
		var err error
		if request, err = parseQueryPlanRequest(req); err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
	}
	timeout := r.cfg.queryPlanTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		response, err := f.respond(queryCtx, req.Info, request)
		switch {
		case err == nil:
			return response
		case errors.Is(err, errStatementGone), errors.Is(err, errPlanGone):
			return funcapi.ErrorResponse(404, "%s", err)
		default:
			return r.queryStoreErrorResponse(queryCtx, queryPlanMethodID, timeout, err)
		}
	})
}

type queryPlanRequest struct {
	statement *queryStoreStatement // nil selects the first one of the list
	planID    int64                // 0 selects the plan with the most total time
}

func parseQueryPlanRequest(req funcapi.RawMethodRequest) (queryPlanRequest, error) {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return queryPlanRequest{}, err
	}
	statement, err := params.String(paramStatement)
	if err != nil {
		return queryPlanRequest{}, err
	}
	plan, err := params.String(paramPlan)
	if err != nil {
		return queryPlanRequest{}, err
	}
	var request queryPlanRequest
	if plan != "" && plan != queryPlanAuto {
		if request.planID, err = strconv.ParseInt(plan, 10, 64); err != nil || request.planID <= 0 {
			return queryPlanRequest{}, errors.New("plan must be auto or a plan ID")
		}
	}
	if statement == noStatementID {
		return queryPlanRequest{}, errors.New("this row names databases without data, so it has no query plan")
	}
	if statement != "" {
		id, ok := parseQueryStoreStatement(statement)
		if !ok {
			return queryPlanRequest{}, errors.New("statement is not one of the listed queries")
		}
		request.statement = &id
	}
	return request, nil
}

var errPlanGone = errors.New("Query Store does not have this plan of the query, or not anymore")

func (f *funcQueryPlan) respond(
	ctx context.Context,
	info bool,
	request queryPlanRequest,
) (*funcapi.FunctionResponse, error) {
	store, err := newQueryStoreReader(ctx, f.router.queryStore)
	if err != nil {
		return nil, err
	}
	reader := &queryPlanReader{
		queryStoreReader: store,
	}

	var listed []listedStatement
	if info || request.statement == nil {
		if listed, err = reader.listStatements(ctx); err != nil {
			return nil, err
		}
	}
	if info {
		return &funcapi.FunctionResponse{
			Status:         200,
			RequiredParams: queryPlanParams(statementOptions(listed, nil), planOptions(nil, 0)),
		}, nil
	}
	if request.statement == nil {
		if len(listed) == 0 {
			return funcapi.UnavailableResponse("Query Store has not recorded any query yet"), nil
		}
		request.statement = &listed[0].queryStoreStatement
	}

	statement, err := reader.statement(ctx, *request.statement)
	if err != nil {
		return nil, err
	}
	shape := statement.plans[0]
	selected := shape.latestPlan()
	if request.planID != 0 {
		for _, candidate := range statement.plans {
			if plan, found := candidate.displayPlan(request.planID); found {
				shape, selected = candidate, plan
				break
			}
		}
		if selected.id != request.planID {
			return nil, errPlanGone
		}
	}
	text, err := reader.planText(ctx, statement.database, selected.id)
	if err != nil {
		return nil, err
	}
	plan, note := f.parse(statement, text)

	if listed == nil {
		// The list is only a convenience here. It must not delay the plan much, or lose it.
		listCtx, cancel := halfOfTimeLeft(ctx, queryPlanListTime)
		defer cancel()
		if listed, err = reader.listStatements(listCtx); err != nil {
			f.router.log.Debugf("query-plan: the list of queries is incomplete: %v", err)
		}
	}
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              f.help(statement, shape, selected, reader.queryStoreReader, note),
		Columns:           queryPlanColumnSet().BuildColumns(),
		Data:              queryPlanData(plan, queryPlanOperators),
		DefaultSortColumn: queryPlanOrderColumn,
		RequiredParams: queryPlanParams(
			statementOptions(listed, statement),
			planOptions(statement.plans, request.planID),
		),
	}, nil
}

// parse returns the operators to show. A plan without usable text has one row that says so, because the runs of the
// plan and the other plans of the query are still useful.
func (f *funcQueryPlan) parse(statement *plannedStatement, text string) (plan *showplan.Plan, note string) {
	unusable := func(name string) *showplan.Plan {
		return &showplan.Plan{
			Operators: []showplan.Operator{
				{
					ID:   1,
					Name: name,
				},
			},
		}
	}
	if text == "" {
		return unusable("Query Store has no operators for this plan"), ""
	}
	literals := statement.text.literals()
	if f.router.cfg.QueryPlan.ShowValues {
		literals = showplan.AllLiterals()
	}
	plan, err := showplan.Parse(text, showplan.Options{
		Database: statement.database,
		Literals: literals,
	})
	if err != nil {
		f.router.log.Debugf("query-plan: cannot read the plan of query %s: %v", statement.optionID(), err)
		return unusable("Netdata cannot read this plan"), ""
	}

	var notes []string
	if plan.Cursor {
		notes = append(notes, "This is a cursor. SQL Server counts its OPEN and FETCH statements as separate runs.")
	}
	var values []string
	for _, parameter := range plan.Parameters {
		if parameter.Value != "" {
			values = append(values, parameter.Name+" = "+parameter.Value)
		}
	}
	switch {
	case len(values) > 0:
		// Query Store keeps the values of the first compile, also when the same plan is compiled again.
		notes = append(notes, "SQL Server first compiled this plan for "+strings.Join(values, ", ")+".")
	case !f.router.cfg.QueryPlan.ShowValues:
		notes = append(notes, "A question mark (?) hides a value that Netdata cannot match to the query text. "+
			"To see all values, turn on functions.query_plan.show_values.")
	}
	return plan, strings.Join(notes, "\n\n")
}

func (f *funcQueryPlan) help(
	statement *plannedStatement,
	shape queryPlanShape,
	selected storedPlan,
	store *queryStoreReader,
	note string,
) string {
	paragraphs := []string{
		"Query: " + statement.text.display(),
		"This is the estimated plan that SQL Server compiled for the query. Its costs and rows are estimates. " +
			"Query Store measures whole runs, not single operators.",
		statement.runsHelp(shape),
		statement.identityHelp(shape, selected),
	}
	if selected.forced {
		text := "SQL Server is told to always use this plan (forced plan)."
		if selected.forceFailures > 0 {
			text += fmt.Sprintf(" It failed to do so %s", formatCount(selected.forceFailures, "time", "times"))
			if selected.forceReason != "" && selected.forceReason != "NONE" {
				text += ", last because of " + selected.forceReason
			}
			text += ", and used another plan."
		}
		paragraphs = append(paragraphs, text)
	}
	if statement.variant {
		paragraphs = append(paragraphs, "SQL Server keeps several variants of this query, one for each range of a "+
			"parameter value. Each variant is a query of its own with the same query hash.")
	}
	paragraphs = append(paragraphs, note)
	paragraphs = append(paragraphs, store.missing.texts()...)
	paragraphs = append(paragraphs, store.offText())
	return strings.Join(slices.DeleteFunc(paragraphs, func(p string) bool { return p == "" }), "\n\n")
}

func (s *plannedStatement) duration() float64 {
	total := 0.0
	for _, plan := range s.plans {
		total += plan.duration
	}
	return total
}

func (s *plannedStatement) runsHelp(shape queryPlanShape) string {
	if shape.runs == 0 {
		return "Query Store has no runs with this plan."
	}
	runs := float64(shape.runs)
	text := fmt.Sprintf(
		"%s with this plan (%s). Averages per run: %s duration, %s CPU, %.0f logical reads, %.0f rows.",
		formatCount(shape.runs, "run", "runs"), formatPeriod(shape.first, shape.last),
		formatMilliseconds(shape.duration/runs), formatMilliseconds(shape.cpu/runs), shape.reads/runs, shape.rows/runs,
	)
	if total := s.duration(); total > 0 && len(s.plans) > 1 {
		text += fmt.Sprintf(" This plan has %s of the total time of the query, which has %d plans.",
			formatShare(shape.duration/total), len(s.plans))
	}
	return text
}

// identityHelp tells a database administrator where to find the plan in other tools.
func (s *plannedStatement) identityHelp(shape queryPlanShape, selected storedPlan) string {
	list := func(name string, ids []int64) string {
		const most = 10
		texts := make([]string, 0, most+1)
		for _, id := range ids[max(0, len(ids)-most):] {
			texts = append(texts, strconv.FormatInt(id, 10))
		}
		if len(ids) > most {
			texts = append(texts, fmt.Sprintf("and %d older", len(ids)-most))
		}
		if len(ids) > 1 {
			name += "s"
		}
		return name + " " + strings.Join(texts, ", ")
	}
	text := "Database " + s.database
	if s.procedure != "" {
		text += ", procedure " + s.procedure
		if len(s.queryIDs) > 1 { // The others can belong to other procedures.
			text += fmt.Sprintf(" (query ID %d)", s.queryID)
		}
	}
	ids := make([]int64, len(shape.plans))
	for i, plan := range shape.plans {
		ids[i] = plan.id
	}
	planIDs := list("plan ID", ids)
	if len(s.queryIDs) > 1 {
		planIDs += fmt.Sprintf(" (this is plan %d for query ID %d)", selected.id, selected.queryID)
	} else if len(ids) > 1 {
		planIDs += fmt.Sprintf(" (this is plan %d)", selected.id)
	}
	return fmt.Sprintf(
		"%s, %s, query hash %s, %s, plan hash %s. First compiled %s.",
		text,
		list("query ID", s.queryIDs),
		s.hash,
		planIDs,
		shape.hash,
		formatUTC(selected.compiled),
	)
}

// statementOptions returns the choices of the query selector. The displayed query has the ID that was requested, which
// can be another one of its query IDs than the one in the list.
func statementOptions(listed []listedStatement, displayed *plannedStatement) []funcapi.ParamOption {
	total := 0.0
	for _, statement := range listed {
		total += statement.duration
	}
	options := make([]funcapi.ParamOption, 0, len(listed)+1)
	found := false
	for _, statement := range listed {
		option := funcapi.ParamOption{
			ID:   statement.optionID(),
			Name: statementLabel(statement.text, statement.database, statement.runs, statement.duration, total),
		}
		if displayed != nil && statement.database == displayed.database &&
			slices.Contains(displayed.queryIDs, statement.queryID) {
			option.ID = displayed.optionID()
			option.Default = true
			found = true
		}
		options = append(options, option)
	}
	if displayed != nil && !found {
		var runs int64
		for _, plan := range displayed.plans {
			runs += plan.runs
		}
		options = append(options, funcapi.ParamOption{
			ID:      displayed.optionID(),
			Name:    statementLabel(displayed.text.display(), displayed.database, runs, displayed.duration(), 0),
			Default: true,
		})
	}
	return options
}

// statementLabel starts with the text, because a selector cuts the end of a long label.
func statementLabel(text, database string, runs int64, duration, total float64) string {
	parts := []string{oneLine(text, queryPlanLabelLength)}
	if total > 0 {
		parts = append(parts, formatShare(duration/total)+" of time")
	}
	if runs > 0 {
		parts = append(parts, formatMilliseconds(duration/float64(runs))+" mean")
	}
	return strings.Join(append(parts, database), " · ")
}

// planOptions returns the choices of the plan selector. As for the query, the displayed plan has the requested ID.
func planOptions(plans []queryPlanShape, selected int64) []funcapi.ParamOption {
	total := 0.0
	for _, plan := range plans {
		total += plan.duration
	}
	options := []funcapi.ParamOption{
		{
			ID:      queryPlanAuto,
			Name:    "The plan with the most total time",
			Default: selected == 0,
		},
	}
	for _, plan := range plans {
		stored, displayed := plan.displayPlan(selected)
		options = append(options, funcapi.ParamOption{
			ID:      strconv.FormatInt(stored.id, 10),
			Name:    plan.label(total, stored),
			Default: displayed,
		})
	}
	return options
}
