// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"errors"
	"strconv"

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

const planHistoryHelp = "Plans that postgres jobs with functions.query_plan.history captured for their charted " +
	"statements. A change is reported when two successive nonempty captures from the same source each find one plan " +
	"and the plan changes. With pg_stat_monitor, bucket expiry can occasionally hide a late call to the previous plan. " +
	"Generic plans are estimates and can change between executions. Restarting the job or " +
	"the Agent resets the 24-hour limit on repeat events for each plan and source. " +
	"Plan and statement text can hold literal values."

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
	fieldCalls               = "PGPLAN_CALLS"
	fieldTotalTime           = "PGPLAN_TOTAL_TIME"
)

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
			fieldTotalTime,
			fieldPlanTruncated,
			fieldStatement,
			fieldPlan,
		},
		DefaultHistogram: fieldEvent,
		VisibleColumns:   []string{fieldEvent},
		Subject:          "PostgreSQL plan history",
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
		fields.AddString(fieldTotalTime, strconv.FormatFloat(ev.TotalTime, 'f', 3, 64))
	}
	addOptional(fields, fieldStatement, ev.Statement)
	addOptional(fields, fieldPlan, ev.Plan)
	return nil
}

func addOptional(fields *eventjournal.Fields, name, value string) {
	if value != "" {
		fields.AddString(name, value)
	}
}
