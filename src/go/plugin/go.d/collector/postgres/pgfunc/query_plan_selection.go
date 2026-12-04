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

func statementParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramStatement,
		Name: "Statement",
		Help: "Supply a nonempty statement ID, or omit the statement field to select the first eligible read statement in the ranked list, ordered by total execution time. " +
			"The selector lists up to functions.top_queries.limit ranked statements, plus the displayed statement if it falls outside that list.",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

// planTarget holds the ranked previews and, for a data request, the statement to plan.
type planTarget struct {
	ranked          []funcapi.ParamOption
	stmt            *planStatement
	listedOnMetrics bool
}

// The dashboard replaces its options on every successful response and needs the displayed ID for its next refresh.
func (t planTarget) selector() []funcapi.ParamConfig {
	options := t.ranked
	if t.stmt != nil {
		displayed := t.stmt.option("") // The target authorized and planned this statement.
		i := slices.IndexFunc(options, func(opt funcapi.ParamOption) bool { return opt.ID == displayed.ID })
		if i >= 0 {
			options[i] = displayed
		} else {
			options = append(options, displayed)
		}
	}
	return []funcapi.ParamConfig{statementParam(options)}
}

func (s planStatement) option(reason string) funcapi.ParamOption {
	return funcapi.ParamOption{
		ID:       statementOptionID(s.id),
		Name:     s.label(reason),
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

func (s planStatement) listingReason() string {
	if s.reason != "" {
		return s.reason
	}
	return s.rolePreview.reason()
}

// The label reads "database · user · statement", with the statement on one line and shortened. A statement
// Netdata does not explain shows its command keyword and the reason instead.
func (s planStatement) label(reason string) string {
	if reason != "" {
		// Only the command keyword: pg_stat_statements keeps the literals of utility statements, such as
		// CREATE ROLE ... PASSWORD, and the reason is all the operator can act on.
		command := s.check.command
		if command == "" || reason == reasonHiddenText {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s (not explained: %s)", orUnknown(s.database), orUnknown(s.user), command,
			reason)
	}
	if s.previewOnly {
		command := s.check.command
		if command == "" {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s · %s (full text checked on selection)", orUnknown(s.database), orUnknown(s.user), command, s.id)
	}
	// A direct lookup can return the full statement. Bound the text before normalizing whitespace.
	preview := strmutil.TruncateText(s.text, maxQueryTextLength)
	text := strmutil.TruncateText(strings.Join(strings.Fields(preview), " "), maxLabelLength)
	return fmt.Sprintf("%s · %s · %s", orUnknown(s.database), orUnknown(s.user), text)
}

func orUnknown(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}

// selectStatement resolves an explicit ID or finds the first eligible statement in the ranking.
func (t *planTarget) selectStatement(
	ctx context.Context,
	timeout functionTimeout,
	source *statementSource,
	listed []planStatement,
	rowID string,
) (*planStatement, *funcapi.FunctionResponse) {
	if rowID != "" {
		return source.requestedStatement(ctx, timeout, listed, rowID)
	}
	// Fetch the first provisional row alone so a successful lookup needs no speculative reads.
	var budget int64
	for i := 0; i < len(listed); {
		if listed[i].listingReason() != "" {
			i++
			continue
		}
		if !listed[i].previewOnly {
			return &listed[i], nil
		}
		ids, end := fullReadBatch(listed, i, budget)
		full, err := source.byIDs(ctx, ids)
		if err != nil {
			return nil, source.readError(ctx, timeout, err, "failed to look up ranked statements")
		}
		var winner *planStatement
		for ; i < end; i++ {
			if listed[i].listingReason() != "" {
				continue
			}
			stmt, ok := full[listed[i].id]
			if !ok {
				t.ranked[i] = listed[i].option("it is no longer in the statistics view")
				continue
			}
			reason := stmt.listingReason()
			t.ranked[i] = stmt.option(reason)
			if winner == nil && reason == "" {
				winner = &stmt
			}
		}
		if winner != nil {
			return winner, nil
		}
		budget = 256 << 10 // target source-text bytes per subsequent lookup
	}
	return nil, funcapi.ErrorResponse(404, "the ranked list from %s contains no statement Netdata can explain", source.src.name)
}

// fullReadBatch starts with a provisional row, even when it exceeds the budget. A complete
// eligible row ends the search window because no lower-ranked candidate could win.
func fullReadBatch(listed []planStatement, start int, budget int64) ([]string, int) {
	ids := []string{listed[start].id}
	remaining := budget - listed[start].sourceBytes
	end := start + 1
	for ; remaining > 0 && end < len(listed); end++ {
		row := &listed[end]
		if row.listingReason() != "" {
			continue
		}
		if !row.previewOnly || row.sourceBytes > remaining {
			break
		}
		ids = append(ids, row.id)
		remaining -= row.sourceBytes
	}
	return ids, end
}

func (s *statementSource) requestedStatement(
	ctx context.Context,
	timeout functionTimeout,
	listed []planStatement,
	id string,
) (*planStatement, *funcapi.FunctionResponse) {
	var stmt planStatement
	i := slices.IndexFunc(listed, func(stmt planStatement) bool { return stmt.id == id })
	if i >= 0 && (!listed[i].previewOnly || listed[i].reason != "") {
		stmt = listed[i]
	} else {
		rows, err := s.byIDs(ctx, []string{id})
		if err != nil {
			return nil, s.readError(ctx, timeout, err, "failed to look up the statement")
		}
		var ok bool
		if stmt, ok = rows[id]; !ok {
			return nil, funcapi.ErrorResponse(404,
				"the statement is no longer in %s. Request info again to refresh the statement choices.", s.src.name)
		}
	}
	if stmt.reason != "" {
		return nil, funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", stmt.reason)
	}
	return &stmt, nil
}
