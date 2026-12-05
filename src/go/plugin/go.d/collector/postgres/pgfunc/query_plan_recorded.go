// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Plan selector choices besides engine plan IDs. Both stay valid for every statement: the dashboard keeps the
// selected ID when the statement changes, and stops requesting data when a response does not offer it.
const (
	paramPlan         = "plan"
	planChoiceAuto    = "auto"    // the recorded plan with the most total time, else the estimated generic plan
	planChoiceGeneric = "generic" // the estimated generic plan
)

// parsePlanChoice reads the plan selector of a data request: auto when omitted.
func parsePlanChoice(params funcapi.RawParams) (string, error) {
	if !params.Has(paramPlan) {
		return planChoiceAuto, nil
	}
	choice, err := params.String(paramPlan)
	if err != nil {
		return "", err
	}
	if choice == planChoiceAuto || choice == planChoiceGeneric {
		return choice, nil
	}
	if id, err := strconv.ParseInt(choice, 10, 64); err == nil && strconv.FormatInt(id, 10) == choice {
		return choice, nil
	}
	return "", errors.New("not auto, generic or a recorded plan ID")
}

// choosePlan reads the statement's recorded plans and resolves the plan choice. With no recorded plan to show, the
// selection explains the statement.
func (s *statsViewReader) choosePlan(
	ctx context.Context,
	timeout functionTimeout,
	request *queryPlanRequest,
	choice string,
	limit int,
) *funcapi.FunctionResponse {
	stmt := request.statement
	request.choice = choice
	if stmt.recordedPlans > 0 {
		requested := ""
		if choice != planChoiceAuto && choice != planChoiceGeneric {
			requested = choice
		}
		plans, err := s.readStatementPlans(ctx, stmt.rowID, requested, limit)
		if err != nil {
			return s.readError(ctx, timeout, err, "failed to read recorded plans")
		}
		request.plans = plans
	}

	switch choice {
	case planChoiceGeneric:
		if stmt.refusal != "" {
			return funcapi.ErrorResponse(
				400,
				"Netdata does not explain this statement: %s. Choose a recorded plan instead.",
				stmt.refusal,
			)
		}
	case planChoiceAuto:
		if len(request.plans) > 0 {
			request.recorded = &request.plans[0]
			return nil
		}
		// The statement was chosen for recorded plans that are gone. Explaining it needs its checked complete text.
		if stmt.previewOnly && stmt.refusal == "" {
			full, err := s.statementsByID(ctx, []string{stmt.rowID})
			if err != nil {
				return s.readError(ctx, timeout, err, "failed to look up the statement")
			}
			checked, ok := full[stmt.rowID]
			if !ok {
				return funcapi.ErrorResponse(
					404,
					"the statement is no longer in %s. Request info again to refresh the statement choices.",
					s.view.name,
				)
			}
			checked.recordedPlans = stmt.recordedPlans
			*stmt = checked
		}
		if stmt.refusal != "" {
			return funcapi.ErrorResponse(404, "the recorded plans of this statement are no longer in %s. "+
				"Request info again to refresh the statement choices.", s.recorded.name())
		}
	default:
		i := slices.IndexFunc(request.plans, func(p recordedPlanSummary) bool { return p.id == choice })
		if i < 0 {
			return funcapi.ErrorResponse(404, "plan %s is not among the recorded plans of this statement in %s: "+
				"it may belong to another statement or have left the view. Choose auto, or request info again to "+
				"refresh the plan choices.", choice, s.recorded.name())
		}
		request.recorded = &request.plans[i]
	}
	return nil
}

func planParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramPlan,
		Name: "Plan",
		Help: "auto (the default) shows the recorded plan with the most total execution time, or the estimated generic plan " +
			"when the statement has no recorded plan. generic asks PostgreSQL for the estimated generic plan. " +
			"The other choices are plans pg_stat_monitor or Aurora PostgreSQL recorded for the statement's executions, " +
			"ranked by total execution time, up to functions.top_queries.limit. A requested plan that ranks lower is " +
			"added as one extra choice.",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

// planOptions offers auto and generic, then the statement's recorded plans. The displayed choice is the default.
func (req *queryPlanRequest) planOptions() []funcapi.ParamOption {
	if req.statement == nil {
		return []funcapi.ParamOption{
			{
				ID:      planChoiceAuto,
				Name:    "Automatic: the recorded plan with the most time, else the estimated generic plan",
				Default: true,
			},
			{ID: planChoiceGeneric, Name: "Estimated generic plan"},
		}
	}
	auto := funcapi.ParamOption{
		ID:   planChoiceAuto,
		Name: "Automatic: estimated generic plan (no recorded plan)",
	}
	if len(req.plans) > 0 {
		auto.Name = "Automatic: recorded plan " + req.plans[0].id + " (the most time)"
	}
	generic := funcapi.ParamOption{
		ID:   planChoiceGeneric,
		Name: "Estimated generic plan",
	}
	if reason := req.notExplained(); reason != "" {
		generic.Name += " (not explained: " + reason + ")"
		generic.Disabled = true
	}
	options := []funcapi.ParamOption{auto, generic}
	for _, plan := range req.plans {
		options = append(options, funcapi.ParamOption{
			ID:   plan.id,
			Name: plan.label(req.recorder.kind),
		})
	}
	for i := range options {
		options[i].Default = options[i].ID == req.choice
	}
	return options
}

const maxPlanRootLabelLength = 64

// label includes the latest bucket start for pg_stat_monitor or the capture time for Aurora.
// pg_stat_monitor can list one plan per literal value; the first node and the time share tell them apart.
func (p recordedPlanSummary) label(kind recordedPlanKind) string {
	var b strings.Builder
	root := strmutil.TruncateText(explain.TextRootLabel(p.firstLine), maxPlanRootLabelLength)
	fmt.Fprintf(&b, "Plan %s: %s · %s", p.id, root, countCalls(p.calls))
	if p.calls > 0 {
		fmt.Fprintf(&b, " · %s mean", formatMillis(p.totalTime/float64(p.calls)))
	}
	if p.allTime > 0 {
		fmt.Fprintf(&b, " · %s of recorded time", formatShare(p.totalTime/p.allTime))
	}
	if !p.seen.IsZero() {
		seen := "latest bucket started"
		if kind == auroraRecorder {
			seen = "captured"
		}
		fmt.Fprintf(&b, " · %s %s", seen, p.seen.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return b.String()
}

func countCalls(n int64) string {
	if n == 1 {
		return "1 call"
	}
	return fmt.Sprintf("%d calls", n)
}

// formatShare shows a fraction as a whole percentage, and a nonzero share below 1% as "<1%".
func formatShare(f float64) string {
	if f > 0 && f < 0.01 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", 100*f)
}

func formatMillis(ms float64) string {
	switch {
	case ms >= 1000:
		return fmt.Sprintf("%.2f s", ms/1000)
	case ms >= 100:
		return fmt.Sprintf("%.0f ms", ms)
	case ms >= 1:
		return fmt.Sprintf("%.2f ms", ms)
	default:
		return fmt.Sprintf("%.3f ms", ms)
	}
}

// recordedPlanResponse shows the selected recorded plan. No planner runs and no target connection opens.
func recordedPlanResponse(request *queryPlanRequest) *funcapi.FunctionResponse {
	plan := request.recorded
	rows := explain.ParseText(plan.text)
	truncated := request.recorder.kind == pgStatMonitorRecorder && plan.textBytes >= explain.PgsmPlanTextLimit
	if truncated {
		rows = append(rows, explain.Row{
			ID:      len(rows) + 1,
			Node:    fmt.Sprintf("(plan cut: pg_stat_monitor keeps at most %d bytes of plan text)", explain.PgsmPlanTextLimit),
			Details: "The rest of the recorded plan is missing.",
		})
	}
	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              recordedPlanHelp(request, rows, truncated),
		Columns:           cs.BuildColumns(),
		Data:              planData(rows),
		DefaultSortColumn: "rowId",
	}
}

// recordedPlanHelp describes the recorded plan: where it comes from, its statistics, its limits and the statement.
func recordedPlanHelp(request *queryPlanRequest, rows []explain.Row, truncated bool) string {
	plan, stmt, recorder := request.recorded, request.statement, request.recorder
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"Recorded plan %s from %s: a plan PostgreSQL used for executions of this statement, as recorded then. "+
			"It is not an estimate made now.\n\n",
		plan.id,
		recorder.name(),
	)
	switch recorder.kind {
	case pgStatMonitorRecorder:
		b.WriteString(
			"pg_stat_monitor records the plan text without costs, so the cost, row and width columns are empty. " +
				"Its plan ID changes with the literal values in the plan, so one statement can have many similar plans.\n",
		)
	case auroraRecorder:
		fmt.Fprintf(
			&b,
			"Aurora captured this plan %s. Aurora normalizes the statement text, but the plan text keeps the "+
				"literal values of the execution it captured.\n",
			auroraCaptureContent(rows),
		)
	}
	fmt.Fprintf(&b, "Plan statistics: %s, %s total, %d rows", countCalls(plan.calls), formatMillis(plan.totalTime), plan.rows)
	if plan.calls > 0 {
		fmt.Fprintf(&b, ", %s mean", formatMillis(plan.totalTime/float64(plan.calls)))
	}
	if plan.allTime > 0 {
		fmt.Fprintf(&b, "; %s of the time of all recorded plans of this statement", formatShare(plan.totalTime/plan.allTime))
	}
	b.WriteString(".\n")
	b.WriteString("Plan text can hold literal values from one execution, such as the values compared in conditions.\n")
	if truncated {
		fmt.Fprintf(
			&b,
			"pg_stat_monitor keeps at most %d bytes of plan text. This plan reached that limit, so its last "+
				"lines are missing and the last node line may be cut.\n",
			explain.PgsmPlanTextLimit,
		)
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s.\n", orUnknown(stmt.database), orUnknown(stmt.roleName))
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}

// auroraCaptureContent says what the captured plan text holds: aurora_stat_plans.with_costs and with_analyze
// decide whether it has estimated costs, measurements of one execution, both or neither.
func auroraCaptureContent(rows []explain.Row) string {
	estimated := slices.ContainsFunc(rows, func(r explain.Row) bool { return r.Estimated })
	measured := slices.ContainsFunc(rows, explain.Row.Measured)
	switch {
	case estimated && measured:
		return "with estimated costs and the EXPLAIN ANALYZE measurements of one execution"
	case measured:
		return "with the EXPLAIN ANALYZE measurements of one execution and without costs, so the cost, row and " +
			"width columns are empty"
	case estimated:
		return "with estimated costs"
	default:
		return "without costs, so the cost, row and width columns are empty"
	}
}

// noRecordedPlanNote explains, after an automatic choice fell back to the estimated plan, why no recorded plan showed.
func (req *queryPlanRequest) noRecordedPlanNote() string {
	if req.choice != planChoiceAuto || req.recorder.note == "" {
		return ""
	}
	if req.recorder.kind == noRecorder {
		return "\n\nNo recorded plan: " + req.recorder.note
	}
	return "\n\nNo recorded plan for this statement: " + req.recorder.note
}
