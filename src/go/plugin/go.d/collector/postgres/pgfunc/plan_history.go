// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"errors"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Plan history is one journal stream that every postgres job writes, under <log dir>/postgres/plan-history.
const (
	PlanHistoryMethodID  = "plan-history"
	PlanHistoryNamespace = "postgres"
	PlanHistoryOwner     = "plan-history"
	planHistoryFunction  = "postgres:" + PlanHistoryMethodID
)

const planHistoryHelp = "The plans of the statements postgres jobs chart, captured every five minutes by jobs with " +
	"functions.query_plan.history: an observed event when a plan is in use, at most once a day per plan, and a " +
	"changed event when a statement's plan differs from its plan in the last capture that found one, naming both " +
	"plans. Estimated generic plans are the plans PostgreSQL chooses now for unknown parameter values; executions " +
	"can use others. An estimated generic plan gets at most one event a day, so a change back to it that day is not " +
	"logged. Recorded plans are plans executions used, as pg_stat_monitor or Aurora PostgreSQL recorded them; when " +
	"several are in use, the statement's plan is the one with the most calls (pg_stat_monitor's in its retained " +
	"buckets, Aurora's since the previous capture), and a recorded plan gets at most one observed and one changed " +
	"event a day. Restarting the job or the Agent resets the daily limits. Plan and statement text can hold literal " +
	"values."

// Journal fields of a plan history event.
const (
	fieldJob                 = "PGPLAN_JOB"
	fieldDatabase            = "PGPLAN_DATABASE"
	fieldUser                = "PGPLAN_USER"
	fieldQueryID             = "PGPLAN_QUERYID"
	fieldEvent               = "PGPLAN_EVENT"
	fieldSource              = "PGPLAN_SOURCE"
	fieldFingerprint         = "PGPLAN_FINGERPRINT"
	fieldPreviousFingerprint = "PGPLAN_PREVIOUS_FINGERPRINT"
	fieldEnginePlanID        = "PGPLAN_ENGINE_PLAN_ID"
	fieldPlanTruncated       = "PGPLAN_PLAN_TRUNCATED"
	fieldPlan                = "PGPLAN_PLAN"
	fieldStatement           = "PGPLAN_STATEMENT"
	fieldStatementID         = "PGPLAN_STATEMENT_ID"
	fieldPreviousPlan        = "PGPLAN_PREVIOUS_PLAN"
	fieldCalls               = "PGPLAN_CALLS"
	fieldCallsPercent        = "PGPLAN_CALLS_PERCENT"
	fieldTotalTime           = "PGPLAN_TOTAL_TIME_MS"
	fieldMeanTime            = "PGPLAN_MEAN_TIME_MS"
)

// planHistoryFieldNames are the names the dashboard shows for the journal fields of an event.
var planHistoryFieldNames = map[string]string{
	"MESSAGE":                "Message",
	fieldJob:                 "Job",
	fieldDatabase:            "Database",
	fieldUser:                "User",
	fieldQueryID:             "Query ID",
	fieldEvent:               "Event",
	fieldSource:              "Plan Source",
	fieldFingerprint:         "Plan Fingerprint",
	fieldPreviousFingerprint: "Previous Plan Fingerprint",
	fieldEnginePlanID:        "Server Plan ID",
	fieldPlanTruncated:       "Plan Truncated",
	fieldPlan:                "Plan",
	fieldStatement:           "Statement",
	fieldStatementID:         "Statement ID",
	fieldPreviousPlan:        "Previous Plan",
	fieldCalls:               "Calls",
	fieldCallsPercent:        "Share of Calls (%)",
	fieldTotalTime:           "Total Time (ms)",
	fieldMeanTime:            "Mean Time (ms)",
}

// planHistoryRowLinks open the statement of an event in Query Plan, on the job that captured it. An event written
// before events carried the statement ID has none.
var planHistoryRowLinks = []funcapi.RowLink{{
	Name:     "Query Plan",
	Help:     "Show the current plans of this statement",
	Function: queryPlanFunction,
	Selections: []funcapi.RowLinkSelection{
		{Param: funcapi.JobParamID, Column: fieldJob},
		{Param: paramStatement, Column: fieldStatementID},
	},
}}

// Journal priorities: notice for a changed plan, info otherwise.
const (
	priorityNotice = "5"
	priorityInfo   = "6"
)

// PlanHistoryFunctionConfig declares the Plan History logs Function. available reports whether the stream exists.
func PlanHistoryFunctionConfig(available func() bool) funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:           PlanHistoryMethodID,
		FunctionName: planHistoryFunction,
		Name:         "Plan History",
		UpdateEvery:  10,
		Help:         planHistoryHelp,
		RequireCloud: true,
		Tags:         "logs",
		ResponseType: "logs",
		Available:    available,
		RawRequest:   true,
	}
}

// NewPlanHistoryHandler answers Plan History requests over root, the postgres namespace directory.
func NewPlanHistoryHandler(root string) *eventjournal.LogsHandler {
	return eventjournal.NewLogsHandler(eventjournal.LogsConfig{
		Dir:                root,
		Method:             PlanHistoryMethodID,
		FunctionName:       planHistoryFunction,
		SourceSelectorName: "Plan History Sources",
		SourceSelectorHelp: "Select the plan history streams to query",
		Help:               planHistoryHelp,
		DefaultFacets: []string{
			fieldJob,
			fieldDatabase,
			fieldUser,
			fieldQueryID,
			fieldEvent,
			fieldSource,
			fieldFingerprint,
		},
		DefaultViewKeys: []string{
			"MESSAGE",
			fieldEvent,
			fieldJob,
			fieldDatabase,
			fieldUser,
			fieldQueryID,
			fieldSource,
			fieldFingerprint,
			fieldPreviousFingerprint,
			fieldEnginePlanID,
			fieldCalls,
			fieldCallsPercent,
			fieldTotalTime,
			fieldMeanTime,
			fieldPlanTruncated,
			fieldStatement,
			fieldPlan,
			fieldPreviousPlan,
			fieldStatementID,
		},
		DefaultHistogram: fieldEvent,
		VisibleColumns:   []string{fieldEvent},
		// A changed event carries both plans; the dashboard offers to compare them in the expanded row.
		CompareColumns: map[string]string{fieldPlan: fieldPreviousPlan},
		SQLColumns:     []string{fieldStatement},
		FieldNames:     planHistoryFieldNames,
		RowLinks:       planHistoryRowLinks,
		Subject:        "PostgreSQL plan history",
	})
}

// PlanEventEncoder writes plan history events as journal fields.
type PlanEventEncoder struct{}

var _ eventjournal.Encoder[*PlanEvent] = PlanEventEncoder{}

var errNilPlanEvent = errors.New("nil plan history event")

func (PlanEventEncoder) Encode(ev *PlanEvent, fields *eventjournal.Fields) error {
	if ev == nil {
		return errNilPlanEvent
	}
	fields.SetTimestamp(ev.Time.UnixMicro(), ev.MonotonicUsec)
	priority := priorityInfo
	if ev.Event == PlanEventChanged {
		priority = priorityNotice
	}
	fields.AddString("MESSAGE", ev.Message)
	fields.AddString("PRIORITY", priority)
	fields.AddString(fieldJob, ev.Job)
	addOptional(fields, fieldDatabase, ev.Database)
	addOptional(fields, fieldUser, ev.User)
	fields.AddInt(fieldQueryID, ev.QueryID)
	fields.AddString(fieldEvent, ev.Event)
	fields.AddString(fieldSource, ev.Source)
	fields.AddString(fieldFingerprint, ev.Fingerprint)
	addOptional(fields, fieldPreviousFingerprint, ev.PreviousFingerprint)
	addOptional(fields, fieldEnginePlanID, ev.EnginePlanID)
	fields.AddString(fieldPlanTruncated, strconv.FormatBool(ev.PlanTruncated))
	if ev.HasStats {
		fields.AddInt(fieldCalls, ev.Calls)
		fields.AddString(fieldCallsPercent, strconv.FormatFloat(ev.CallsPercent, 'f', 1, 64))
		fields.AddString(fieldTotalTime, strconv.FormatFloat(ev.TotalTime, 'f', 3, 64))
		if ev.Calls > 0 {
			fields.AddString(fieldMeanTime, strconv.FormatFloat(ev.TotalTime/float64(ev.Calls), 'f', 3, 64))
		}
	}
	addOptional(fields, fieldStatement, ev.Statement)
	addOptional(fields, fieldStatementID, ev.StatementID)
	addOptional(fields, fieldPlan, ev.Plan)
	addOptional(fields, fieldPreviousPlan, ev.PreviousPlan)
	return nil
}

func addOptional(fields *eventjournal.Fields, name, value string) {
	if value != "" {
		fields.AddString(name, value)
	}
}

// Plan history events.
const (
	PlanEventObserved = "observed" // a plan in use, first seen or confirmed
	PlanEventChanged  = "changed"  // the statement's plan, which replaced another
)

// Plan sources of plan history events. Fingerprints compare only within one source.
const (
	PlanSourceGeneric       = "generic"
	PlanSourcePgStatMonitor = "pg_stat_monitor"
	PlanSourceAurora        = "aurora"
)

// PlanEvent is one plan history event: a plan a statement used, when capture first saw it, saw it replace the
// statement's previous plan or confirmed it.
type PlanEvent struct {
	// Time is when the event was written: the plan history writer sets it, and with it Job and MonotonicUsec.
	Time                time.Time
	Job                 string
	Database            string
	User                string
	QueryID             int64
	Event               string
	Source              string
	Fingerprint         string
	PreviousFingerprint string
	EnginePlanID        string
	// PlanTruncated reports that Plan misses the end of the plan: the provider cut the recorded text, or the event
	// limit did.
	PlanTruncated bool
	Plan          string
	// PreviousPlan is the text of the plan a changed event's plan replaced, cut like Plan.
	PreviousPlan string
	Statement    string
	// StatementID is the statement's option ID in Query Plan's statement selector.
	StatementID string
	// Recorded plans carry the provider's statistics for the plans with this fingerprint: pg_stat_monitor's in its
	// retained buckets, Aurora's since its last statistics reset.
	HasStats  bool
	Calls     int64
	TotalTime float64 // milliseconds
	// CallsPercent is the plan's share of the statement's calls among the plans in use: pg_stat_monitor's calls in
	// its retained buckets, Aurora's calls since the previous capture.
	CallsPercent float64
	Message      string
	// MonotonicUsec is the boot-time clock in microseconds when the event was written.
	MonotonicUsec int64
}
