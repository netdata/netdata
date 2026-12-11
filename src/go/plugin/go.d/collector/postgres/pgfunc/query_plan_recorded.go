// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Plan selector choices besides recorded plan fingerprints. Both are choices for every statement, so a client that
// keeps the plan choice when the statement changes gets the plan or, for generic and a statement Netdata does not
// explain, a refusal that says why.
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
	if choice == planChoiceAuto || choice == planChoiceGeneric || fingerprintChoice.MatchString(choice) {
		return choice, nil
	}
	if id, err := strconv.ParseInt(choice, 10, 64); err == nil && strconv.FormatInt(id, 10) == choice {
		return choice, nil
	}
	return "", errors.New("not auto, generic or a recorded plan")
}

// fingerprintChoice matches a plan fingerprint, the ID of a recorded plan choice. A plan with nothing complete to
// fingerprint keeps its engine plan ID, an integer.
var fingerprintChoice = regexp.MustCompile(`^[0-9a-f]{16}$`)

// choosePlan reads the statement's recorded plans and resolves the plan choice among all their shapes; the plan
// selector lists up to limit of them. With no recorded plan to show, the selection explains the statement.
func (s *statsViewReader) choosePlan(
	ctx context.Context,
	request *queryPlanRequest,
	choice string,
	limit int,
) *funcapi.FunctionResponse {
	stmt := request.statement
	request.choice = choice
	request.planLimit = limit
	if stmt.recordedPlans > 0 {
		plans, err := s.readStatementPlans(ctx, stmt.rowID)
		if err != nil {
			return s.readError(ctx, err, "failed to read recorded plans")
		}
		request.plans = groupRecordedPlans(s.recorded, plans)
	}

	switch choice {
	case planChoiceGeneric:
		if stmt.refusal != "" {
			return notExplainedResponse(stmt.refusal + ". Choose a recorded plan instead.")
		}
	case planChoiceAuto:
		if len(request.plans) > 0 {
			request.recorded = &request.plans[0]
			return nil
		}
		// The statement was chosen for recorded plans that are gone. Explaining it needs its checked complete text.
		if stmt.previewOnly && stmt.refusal == "" {
			checked, resp := s.currentStatement(ctx, stmt.rowID)
			if resp != nil {
				return resp
			}
			checked.recordedPlans = stmt.recordedPlans
			*stmt = checked
		}
		if stmt.refusal != "" {
			return funcapi.ErrorResponse(404, "the recorded plans of this statement are no longer in %s. "+
				"Request info again to refresh the statement choices.", s.recorded.name())
		}
	default:
		if s.recorded.kind == noRecorder {
			return funcapi.ErrorResponse(404, "plan %s is not available: this server records no plans. %s "+
				"Choose auto or generic.", choice, s.recorded.note)
		}
		i := slices.IndexFunc(request.plans, func(p recordedPlanSummary) bool { return p.id == choice })
		if i < 0 {
			return funcapi.ErrorResponse(404, "plan %s is not among the recorded plans of this statement in %s: "+
				"it may belong to another statement or have left the view. "+
				"Choose auto, or request info again to refresh the plan choices.", choice, s.recorded.name())
		}
		request.recorded = &request.plans[i]
	}
	return nil
}

func planParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramPlan,
		Name: "Plan",
		Help: fmt.Sprintf("auto (the default) shows the recorded plan with the most execution time, or the estimated "+
			"generic plan when the statement has no recorded plan. generic asks PostgreSQL for the estimated generic "+
			"plan now. The other choices are the plans executions used, as pg_stat_monitor or Aurora PostgreSQL "+
			"recorded them, one per plan shape, ranked by execution time, up to functions.top_queries.limit; plans that "+
			"differ only in their literal values are one shape, and so are pg_stat_monitor plans alike in their first "+
			"%d bytes without values. Each choice sums all the plan IDs of its shape. The choice ID is the plan's "+
			"fingerprint, the one Plan History events carry.", explain.PgsmFingerprintBudget),
		Selection:       funcapi.ParamSelect,
		Options:         options,
		UniqueView:      true,
		DependsOn:       []string{paramStatement},
		UnsetOnNotFound: true,
		AcceptsUnlisted: true,
	}
}

// planOptions offers auto and generic, then the statement's recorded plans up to planLimit, and the displayed plan
// when it ranks lower. The displayed choice is the default.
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
		auto.Name = "Automatic: the recorded plan with the most time"
	}
	generic := funcapi.ParamOption{
		ID:   planChoiceGeneric,
		Name: "Estimated generic plan",
	}
	if reason := req.notExplained(); reason != "" {
		generic.Name += " (" + selectorReason(reason) + ")"
		generic.Disabled = true
	}
	options := []funcapi.ParamOption{auto, generic}
	for i, plan := range req.plans {
		if i >= req.planLimit && (req.recorded == nil || plan.id != req.recorded.id) {
			continue
		}
		options = append(options, funcapi.ParamOption{
			ID:   plan.id,
			Name: plan.label(),
		})
	}
	for i := range options {
		options[i].Default = options[i].ID == req.choice
	}
	return options
}

// recordedPlanSummary is one plan shape the provider recorded for the selected statement: its plan IDs with one
// fingerprint, the summed statistics of their executions, and the text of the plan ID with the most time.
type recordedPlanSummary struct {
	// id is the fingerprint, which Plan History events carry, or the engine plan ID of a plan with nothing
	// complete to fingerprint.
	id        string
	planID    string // the engine plan ID of text
	planIDs   int    // engine plan IDs with this shape: pg_stat_monitor records one per literal value
	calls     int64
	totalTime float64 // milliseconds
	rows      int64
	seen      time.Time // the latest of the plan IDs: pg_stat_monitor bucket start, Aurora capture time
	text      string
	textCut   bool    // the recorder cut text
	allTime   float64 // total time of all recorded plans of the statement
}

// groupRecordedPlans groups plan IDs, ranked by total time, into plan shapes ranked by total time.
func groupRecordedPlans(recorder planRecorder, plans []recordedPlan) []recordedPlanSummary {
	var shapes []recordedPlanSummary
	index := make(map[string]int)
	for _, plan := range plans {
		id, cut := recorder.fingerprint(plan.text, plan.textBytes)
		if id == "" {
			id = plan.id
		}
		i, ok := index[id]
		if !ok {
			i = len(shapes)
			index[id] = i
			shapes = append(shapes, recordedPlanSummary{
				id:      id,
				planID:  plan.id,
				text:    plan.text,
				textCut: cut,
				allTime: plan.allTime,
			})
		}
		shape := &shapes[i]
		shape.planIDs++
		shape.calls += plan.calls
		shape.totalTime += plan.totalTime
		shape.rows += plan.rows
		if plan.seen.After(shape.seen) {
			shape.seen = plan.seen
		}
	}
	slices.SortStableFunc(shapes, func(a, b recordedPlanSummary) int { return cmp.Compare(b.totalTime, a.totalTime) })
	return shapes
}

// label leads with the tables and indexes the plan reads, which tell plans apart, then what ranks it.
func (p recordedPlanSummary) label() string {
	parts := []string{textPlanSummary(p.text, p.textCut)}
	if p.allTime > 0 {
		parts = append(parts, formatShare(p.totalTime/p.allTime)+" of time")
	}
	if p.calls > 0 {
		parts = append(parts, formatMillis(p.totalTime/float64(p.calls))+" mean")
	}
	parts = append(parts, countCalls(p.calls))
	if p.planIDs > 1 {
		parts = append(parts, fmt.Sprintf("%d plan IDs", p.planIDs))
	}
	return strings.Join(parts, " · ")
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

func formatSeen(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// recordedPlanResponse shows the selected recorded plan. No planner runs and no target connection opens.
func recordedPlanResponse(request *queryPlanRequest) *funcapi.FunctionResponse {
	plan := request.recorded
	rows := explain.ParseText(plan.text)
	truncated := plan.textCut
	if truncated {
		rows = append(rows, explain.Row{
			ID:      len(rows) + 1,
			Node:    fmt.Sprintf("(plan cut: pg_stat_monitor keeps at most %d bytes of plan text)", explain.PgsmPlanTextLimit),
			Details: "The rest of the recorded plan is missing.",
		})
	}
	return planTableResponse(recordedPlanHelp(request, rows, truncated), rows)
}

// recordedPlanHelp leads with the statement, then what the recorded plan is and its statistics, and its source's
// limits.
func recordedPlanHelp(request *queryPlanRequest, rows []explain.Row, truncated bool) string {
	plan, stmt, recorder := request.recorded, request.statement, request.recorder
	var b strings.Builder
	b.WriteString(statementHelp(stmt))
	fmt.Fprintf(&b, "Recorded plan %s: a plan executions of this statement used, as %s recorded it, not an estimate "+
		"made now. %s, %s total", plan.id, recorder.name(), countCalls(plan.calls), formatMillis(plan.totalTime))
	if plan.calls > 0 {
		fmt.Fprintf(&b, ", %s mean", formatMillis(plan.totalTime/float64(plan.calls)))
	}
	fmt.Fprintf(&b, ", %d rows", plan.rows)
	if plan.allTime > 0 {
		fmt.Fprintf(&b, "; %s of the time of the statement's recorded plans", formatShare(plan.totalTime/plan.allTime))
	}
	b.WriteString(".\n")
	switch recorder.kind {
	case pgStatMonitorRecorder:
		if !plan.seen.IsZero() {
			fmt.Fprintf(&b, "Its latest pg_stat_monitor bucket started %s. ", formatSeen(plan.seen))
		}
		if plan.planIDs > 1 {
			fmt.Fprintf(&b, "pg_stat_monitor records one plan ID per set of literal values; this plan groups %d plan IDs "+
				"with the same shape in their first %d bytes without values. ", plan.planIDs, explain.PgsmFingerprintBudget)
		}
		fmt.Fprintf(&b, "The text shown is plan ID %s, with the literal values of one execution. pg_stat_monitor "+
			"records no costs, so the table has no cost columns.\n", plan.planID)
	case auroraRecorder:
		if !plan.seen.IsZero() {
			fmt.Fprintf(&b, "Aurora last captured it %s. ", formatSeen(plan.seen))
		}
		fmt.Fprintf(&b, "The text shown is plan ID %s, which Aurora captured with the literal values of one execution, "+
			"%s.\n", plan.planID, auroraCaptureContent(rows))
	}
	if truncated {
		fmt.Fprintf(&b, "pg_stat_monitor keeps at most %d bytes of plan text. This plan reached that limit, so its last "+
			"lines are missing and the last node line may be cut.\n", explain.PgsmPlanTextLimit)
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s.", orUnknown(stmt.database), orUnknown(stmt.roleName))
	return b.String()
}

// statementHelp starts the help of a plan with the statement it belongs to, as the statistics view recorded it.
func statementHelp(stmt *viewStatement) string {
	return "Statement: " + strmutil.TruncateText(stmt.text, maxQueryTextLength) + "\n\n"
}

// auroraCaptureContent says what the captured plan text holds: aurora_stat_plans.with_costs and with_analyze
// decide whether it has estimated costs, measurements of one execution, both or neither.
func auroraCaptureContent(rows []explain.Row) string {
	estimated := slices.ContainsFunc(rows, func(r explain.Row) bool { return r.Estimated })
	measured := slices.ContainsFunc(rows, explain.Row.Measured)
	switch {
	case estimated && measured:
		return "with estimated costs and EXPLAIN ANALYZE measurements (in the Details column)"
	case measured:
		return "with EXPLAIN ANALYZE measurements (in the Details column) and no costs, so the table has no cost columns"
	case estimated:
		return "with estimated costs"
	default:
		return "without costs, so the table has no cost columns"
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
