// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	maxStatementLabelLength = 160
	fullReadBatchBytes      = 256 << 10 // target source-text bytes after checking the first candidate
)

func statementParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramStatement,
		Name: "Statement",
		Help: "The statements of the query statistics view with the most execution time, up to " +
			"functions.top_queries.limit, each labelled with its text, then its share of their time, its mean time, " +
			"database and user; a displayed statement outside them has no share. Statements that can never show a plan, such " +
			"as utility commands and data changes without a recorded plan, are left out. A statement Netdata does " +
			"not explain says why: for example, statements of roles that cannot assume the monitoring role need " +
			"functions.query_plan.plan_all_statements. Without a choice, the first statement with a plan to show is " +
			"displayed, skipping Netdata's own statements when another has one. A statement opened from a Top " +
			"Queries row is accepted even when it is not among these choices.",
		Selection:       funcapi.ParamSelect,
		Options:         options,
		UniqueView:      true,
		DependsOn:       []string{funcapi.JobParamID},
		UnsetOnNotFound: true,
		AcceptsUnlisted: true,
	}
}

// selector offers the listed statements that can show a plan, with the displayed one as the default: the first
// enabled option can be another statement that has recorded plans. The dashboard replaces its options on every
// successful response and needs the displayed ID for its next refresh.
func (req *queryPlanRequest) selector() []funcapi.ParamConfig {
	var options []funcapi.ParamOption
	for _, stmt := range req.listed {
		if !stmt.neverPlanned() {
			options = append(options, stmt.option(stmt.refusalReason(), req.listedTime))
		}
	}
	if req.statement != nil {
		// A requested statement outside the listing has no share of the listed statements' time.
		listedTime := 0.0
		if slices.ContainsFunc(req.listed, func(s viewStatement) bool { return s.rowID == req.statement.rowID }) {
			listedTime = req.listedTime
		}
		displayed := req.statement.option(req.notExplained(), listedTime)
		displayed.Default = true
		i := slices.IndexFunc(options, func(opt funcapi.ParamOption) bool { return opt.ID == displayed.ID })
		if i >= 0 {
			options[i] = displayed
		} else {
			options = append(options, displayed)
		}
	}
	return []funcapi.ParamConfig{statementParam(options), planParam(req.planOptions())}
}

// notExplained is the reason the displayed statement has no estimated generic plan: none for an explained
// statement, which passed the target's checks, else the listing's reason. A recorded plan shows without them.
func (req *queryPlanRequest) notExplained() string {
	if req.statement == nil || req.recorded == nil {
		return ""
	}
	return req.statement.refusalReason()
}

// option is the statement's selector choice. A statement Netdata does not explain stays selectable when it has
// recorded plans. listedTime is the total time of the listed statements.
func (s viewStatement) option(reason string, listedTime float64) funcapi.ParamOption {
	name := s.label(listedTime) + " (" + selectorReason(reason) + ")"
	switch {
	case reason == "":
		name = s.label(listedTime)
	case s.recordedPlans > 0:
		name, reason = s.label(listedTime)+" (recorded plans only; "+selectorReason(reason)+")", ""
	}
	return funcapi.ParamOption{
		ID:       statementOptionID(s.rowID),
		Name:     name,
		Disabled: reason != "",
	}
}

// statementOptionID encodes a statement's identity, the raw top-queries Row ID, as the selector option ID that Top
// Queries also returns as its Row ID. The raw form holds spaces and commas: the Agent splits the arguments of a
// function call on spaces, and the dashboard joins selections with commas in its URL.
func statementOptionID(rowID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(rowID))
}

// requestedRowID decodes the statement option ID a request names into the raw Row ID.
func requestedRowID(requested string) (string, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(requested)
	if err != nil {
		return "", false
	}
	rowID := string(decoded)
	return rowID, strings.HasPrefix(rowID, "[") && json.Valid(decoded)
}

func (s viewStatement) refusalReason() string {
	if s.refusal != "" {
		return s.refusal
	}
	return s.rolePreview.reason()
}

// label reads "text · share of time · mean · database · user", with the text on one line and shortened. It leads with
// the text because a selector shows the start of a long label. A statement whose text may hold literals Netdata cannot
// recognize, such as a utility command, shows its command keyword instead.
func (s viewStatement) label(listedTime float64) string {
	parts := []string{s.labelText()}
	if listedTime > 0 && s.totalTime > 0 {
		parts = append(parts, formatShare(s.totalTime/listedTime)+" of time")
	}
	if s.calls > 0 {
		parts = append(parts, formatMillis(s.totalTime/float64(s.calls))+" mean")
	}
	parts = append(parts, orUnknown(s.database), orUnknown(s.roleName))
	return strings.Join(parts, " · ")
}

func (s viewStatement) labelText() string {
	switch s.refusal {
	case reasonNotRead, reasonCreatesTable, reasonUnreadable, reasonStructure, reasonMultiple,
		reasonSQLASCII, reasonNoDatabase:
		if s.command != "" {
			return s.command
		}
		return "statement"
	case reasonHiddenText:
		return "text hidden"
	}
	if strings.HasPrefix(s.refusal, reasonEncodingPrefix) {
		return "statement"
	}
	return oneLine(s.text, maxStatementLabelLength)
}

// oneLine returns the text on one line, shortened to limit bytes. A direct lookup can return the full statement, so
// the text is bounded before its whitespace is normalized.
func oneLine(text string, limit int) string {
	preview := strmutil.TruncateText(text, maxQueryTextLength)
	return strmutil.TruncateText(strings.Join(strings.Fields(preview), " "), limit)
}

// neverPlanned reports a statement that can never show a plan: Netdata does not explain statements of its kind, its
// text cannot be used, or its database or row is gone, and the provider recorded no plan for it. The selector leaves
// it out.
func (s viewStatement) neverPlanned() bool {
	if s.recordedPlans > 0 {
		return false
	}
	switch s.refusal {
	case reasonNotRead, reasonCreatesTable, reasonModifiesData, reasonLocksRows, reasonUnreadable, reasonStructure,
		reasonMultiple, reasonNoDatabase, reasonSQLASCII, reasonGone:
		return true
	}
	return strings.HasPrefix(s.refusal, reasonEncodingPrefix)
}

// selectorReason shortens a reason for a selector label; the error response of a request gives it in full.
func selectorReason(reason string) string {
	switch reason {
	case reasonRoleCannotAssume:
		return "not explained: needs plan_all_statements"
	case reasonHiddenText:
		return "grant the monitoring user pg_read_all_stats"
	case reasonTruncated:
		return "not explained: pg_stat_monitor shortened its text"
	default:
		return "not explained: " + reason
	}
}

func orUnknown(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}

// selectionRule says which statements a request can show: with acceptRecorded, a statement with recorded plans
// needs neither an explainable text nor its complete text; with skipOwn, Netdata's own statements are not shown.
type selectionRule struct {
	acceptRecorded bool
	skipOwn        bool
}

func (rule selectionRule) recorded(s *viewStatement) bool {
	return rule.acceptRecorded && s.recordedPlans > 0
}

func (rule selectionRule) excludes(s *viewStatement) bool {
	return rule.skipOwn && s.own || s.refusalReason() != "" && !rule.recorded(s)
}

func (rule selectionRule) eligibleWithoutFullText(s *viewStatement) bool {
	return !s.previewOnly || rule.recorded(s)
}

// firstEligibleStatement returns the first listed statement with a plan to show, skipping Netdata's own statements
// when another has one. It updates the listed statements whose complete text it reads.
func (s *statsViewReader) firstEligibleStatement(
	ctx context.Context,
	listed []viewStatement,
	rule selectionRule,
) (*viewStatement, *funcapi.FunctionResponse) {
	stmt, resp := s.firstEligible(ctx, listed, selectionRule{acceptRecorded: rule.acceptRecorded, skipOwn: true})
	if resp != nil && resp.Status == 404 {
		return s.firstEligible(ctx, listed, rule)
	}
	return stmt, resp
}

func (s *statsViewReader) firstEligible(
	ctx context.Context,
	listed []viewStatement,
	rule selectionRule,
) (*viewStatement, *funcapi.FunctionResponse) {
	// Fetch the first provisional row alone so a successful lookup needs no speculative reads.
	var budget int64
	for i := 0; i < len(listed); {
		if rule.excludes(&listed[i]) {
			i++
			continue
		}
		if rule.eligibleWithoutFullText(&listed[i]) {
			return &listed[i], nil
		}
		ids, end := fullReadBatch(listed, i, budget, rule)
		full, err := s.statementsByID(ctx, ids)
		if err != nil {
			return nil, s.readError(ctx, err, "failed to look up ranked statements")
		}
		var winner *viewStatement
		for ; i < end; i++ {
			if rule.excludes(&listed[i]) {
				continue
			}
			stmt, ok := full[listed[i].rowID]
			if !ok {
				listed[i].recordedPlans, listed[i].refusal = 0, reasonGone
				continue
			}
			stmt.keepListedCounters(&listed[i])
			listed[i] = stmt
			if winner == nil && !rule.excludes(&listed[i]) {
				winner = &listed[i]
			}
		}
		if winner != nil {
			return winner, nil
		}
		budget = fullReadBatchBytes
	}
	if rule.acceptRecorded {
		return nil, funcapi.ErrorResponse(404,
			"the ranked list from %s contains no statement with a recorded plan or that Netdata can explain", s.view.name)
	}
	return nil, funcapi.ErrorResponse(404, "the ranked list from %s contains no statement Netdata can explain", s.view.name)
}

// fullReadBatch starts with a provisional row, even when it exceeds the budget. A complete
// eligible row ends the search window because no lower-ranked candidate could win.
func fullReadBatch(listed []viewStatement, start int, budget int64, rule selectionRule) ([]string, int) {
	ids := []string{listed[start].rowID}
	remaining := budget - listed[start].sourceBytes
	end := start + 1
	for ; remaining > 0 && end < len(listed); end++ {
		row := &listed[end]
		if rule.excludes(row) {
			continue
		}
		if rule.eligibleWithoutFullText(row) || row.sourceBytes > remaining {
			break
		}
		ids = append(ids, row.rowID)
		remaining -= row.sourceBytes
	}
	return ids, end
}

// keepListedCounters gives a statement read again for its complete text the counters the listing returned, so every
// selector label divides counters of the same read by the listed total.
func (s *viewStatement) keepListedCounters(listed *viewStatement) {
	s.calls, s.totalTime = listed.calls, listed.totalTime
}

func (s *statsViewReader) requestedStatement(
	ctx context.Context,
	listed []viewStatement,
	id string,
) (*viewStatement, *funcapi.FunctionResponse) {
	var stmt viewStatement
	i := slices.IndexFunc(listed, func(stmt viewStatement) bool { return stmt.rowID == id })
	if i >= 0 && (!listed[i].previewOnly || listed[i].refusal != "") {
		stmt = listed[i]
	} else {
		var resp *funcapi.FunctionResponse
		if stmt, resp = s.currentStatement(ctx, id); resp != nil {
			return nil, resp
		}
		if i >= 0 {
			stmt.keepListedCounters(&listed[i])
		}
	}
	// The plan choice decides whether a statement with recorded plans needs to be explainable.
	if stmt.refusal != "" && stmt.recordedPlans == 0 {
		return nil, notExplainedResponse(stmt.refusal)
	}
	return &stmt, nil
}
