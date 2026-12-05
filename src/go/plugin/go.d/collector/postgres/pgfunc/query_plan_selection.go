// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
		Help: "Supply a nonempty statement ID, or omit the statement field to select the first statement in the ranked " +
			"list, ordered by total execution time, that has a plan to show: a recorded plan, or a read statement " +
			"Netdata can explain. The selector lists up to functions.top_queries.limit ranked statements, plus the " +
			"displayed statement if it falls outside that list.",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

// queryPlanRequest holds the ranked previews and, for a data request, the statement and the plan to show.
type queryPlanRequest struct {
	options           []funcapi.ParamOption
	statement         *viewStatement
	sharedMetricsConn bool

	recorder planRecorder
	choice   string                // the plan selector value
	plans    []recordedPlanSummary // the statement's recorded plans
	recorded *recordedPlanSummary  // the recorded plan to show; nil to explain the statement
}

// The dashboard replaces its options on every successful response and needs the displayed ID for its next refresh.
func (s queryPlanRequest) selector() []funcapi.ParamConfig {
	options := s.options
	if s.statement != nil {
		// The displayed statement is the default: the first enabled option can be another statement that has
		// recorded plans.
		displayed := s.statement.option(s.notExplained())
		displayed.Default = true
		i := slices.IndexFunc(options, func(opt funcapi.ParamOption) bool { return opt.ID == displayed.ID })
		if i >= 0 {
			options[i] = displayed
		} else {
			options = append(options, displayed)
		}
	}
	return []funcapi.ParamConfig{statementParam(options), planParam(s.planOptions())}
}

// notExplained is the reason the displayed statement has no estimated generic plan: none for an explained
// statement, which passed the target's checks, else the listing's reason. A recorded plan shows without them.
func (s queryPlanRequest) notExplained() string {
	if s.statement == nil || s.recorded == nil {
		return ""
	}
	return s.statement.refusalReason()
}

// option is the statement's selector choice. A statement Netdata does not explain stays selectable when it has
// recorded plans.
func (s viewStatement) option(reason string) funcapi.ParamOption {
	name := s.label(reason)
	if reason != "" && s.recordedPlans > 0 {
		name, reason = s.label("")+" (recorded plans only; not explained: "+reason+")", ""
	}
	return funcapi.ParamOption{
		ID:       statementOptionID(s.rowID),
		Name:     name,
		Disabled: reason != "",
	}
}

// statementOptionID encodes a top-queries Row ID as a selector option ID. Row IDs hold spaces, and the Agent splits
// the arguments of a function call on spaces.
func statementOptionID(rowID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(rowID))
}

// requestedRowID returns the Row ID a request names: an option ID, or a top-queries Row ID as is.
func requestedRowID(requested string) (string, bool) {
	rowID := requested
	if !strings.HasPrefix(rowID, "[") {
		decoded, err := base64.RawURLEncoding.DecodeString(requested)
		if err != nil {
			return "", false
		}
		rowID = string(decoded)
	}
	return rowID, strings.HasPrefix(rowID, "[") && json.Valid([]byte(rowID))
}

func (s viewStatement) refusalReason() string {
	if s.refusal != "" {
		return s.refusal
	}
	return s.rolePreview.reason()
}

// The label reads "database · user · statement", with the statement on one line and shortened. A statement
// Netdata does not explain shows its command keyword and the reason instead.
func (s viewStatement) label(reason string) string {
	prefix := orUnknown(s.database) + " · " + orUnknown(s.roleName) + " · "
	command := s.command
	if command == "" {
		command = "statement"
	}
	if reason != "" {
		// Utility statements may retain literals. Show only the command and refusal.
		return fmt.Sprintf("%s%s (not explained: %s)", prefix, command, reason)
	}
	if s.previewOnly {
		return fmt.Sprintf("%s%s · %s (full text checked before explaining)", prefix, command, s.rowID)
	}
	// A direct lookup can return the full statement. Bound the text before normalizing whitespace.
	preview := strmutil.TruncateText(s.text, maxQueryTextLength)
	text := strmutil.TruncateText(strings.Join(strings.Fields(preview), " "), maxStatementLabelLength)
	return prefix + text
}

func orUnknown(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}

// selectionRule says which statements a request can show: with acceptRecorded, a statement with recorded plans
// needs neither an explainable text nor its complete text.
type selectionRule struct {
	acceptRecorded bool
}

func (f selectionRule) recorded(s *viewStatement) bool {
	return f.acceptRecorded && s.recordedPlans > 0
}

func (f selectionRule) excludes(s *viewStatement) bool {
	return s.refusalReason() != "" && !f.recorded(s)
}

func (f selectionRule) eligibleWithoutFullText(s *viewStatement) bool {
	return !s.previewOnly || f.recorded(s)
}

// firstEligibleStatement updates the ranked options as it checks their complete text.
func (s *statsViewReader) firstEligibleStatement(
	ctx context.Context,
	timeout functionTimeout,
	listed []viewStatement,
	options []funcapi.ParamOption,
	filter selectionRule,
) (*viewStatement, *funcapi.FunctionResponse) {
	// Fetch the first provisional row alone so a successful lookup needs no speculative reads.
	var budget int64
	for i := 0; i < len(listed); {
		if filter.excludes(&listed[i]) {
			i++
			continue
		}
		if filter.eligibleWithoutFullText(&listed[i]) {
			return &listed[i], nil
		}
		ids, end := fullReadBatch(listed, i, budget, filter)
		full, err := s.statementsByID(ctx, ids)
		if err != nil {
			return nil, s.readError(ctx, timeout, err, "failed to look up ranked statements")
		}
		var winner *viewStatement
		for ; i < end; i++ {
			if filter.excludes(&listed[i]) {
				continue
			}
			stmt, ok := full[listed[i].rowID]
			if !ok {
				gone := listed[i]
				gone.recordedPlans = 0
				options[i] = gone.option("it is no longer in the statistics view")
				continue
			}
			options[i] = stmt.option(stmt.refusalReason())
			if winner == nil && !filter.excludes(&stmt) {
				winner = &stmt
			}
		}
		if winner != nil {
			return winner, nil
		}
		budget = fullReadBatchBytes
	}
	if filter.acceptRecorded {
		return nil, funcapi.ErrorResponse(404,
			"the ranked list from %s contains no statement with a recorded plan or that Netdata can explain", s.view.name)
	}
	return nil, funcapi.ErrorResponse(404, "the ranked list from %s contains no statement Netdata can explain", s.view.name)
}

// fullReadBatch starts with a provisional row, even when it exceeds the budget. A complete
// eligible row ends the search window because no lower-ranked candidate could win.
func fullReadBatch(listed []viewStatement, start int, budget int64, filter selectionRule) ([]string, int) {
	ids := []string{listed[start].rowID}
	remaining := budget - listed[start].sourceBytes
	end := start + 1
	for ; remaining > 0 && end < len(listed); end++ {
		row := &listed[end]
		if filter.excludes(row) {
			continue
		}
		if filter.eligibleWithoutFullText(row) || row.sourceBytes > remaining {
			break
		}
		ids = append(ids, row.rowID)
		remaining -= row.sourceBytes
	}
	return ids, end
}

func (s *statsViewReader) requestedStatement(
	ctx context.Context,
	timeout functionTimeout,
	listed []viewStatement,
	id string,
) (*viewStatement, *funcapi.FunctionResponse) {
	var stmt viewStatement
	i := slices.IndexFunc(listed, func(stmt viewStatement) bool { return stmt.rowID == id })
	if i >= 0 && (!listed[i].previewOnly || listed[i].refusal != "") {
		stmt = listed[i]
	} else {
		rows, err := s.statementsByID(ctx, []string{id})
		if err != nil {
			return nil, s.readError(ctx, timeout, err, "failed to look up the statement")
		}
		var ok bool
		if stmt, ok = rows[id]; !ok {
			return nil, funcapi.ErrorResponse(404,
				"the statement is no longer in %s. Request info again to refresh the statement choices.", s.view.name)
		}
	}
	// The plan choice decides whether a statement with recorded plans needs to be explainable.
	if stmt.refusal != "" && stmt.recordedPlans == 0 {
		return nil, funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", stmt.refusal)
	}
	return &stmt, nil
}
