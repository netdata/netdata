// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
)

// Values of sysjobhistory.run_status for a finished job.
const (
	runStatusFailed    = 0
	runStatusSucceeded = 1
	runStatusCanceled  = 3
)

const (
	jobExecutionUnknown  = "unknown"
	jobExecutionOK       = "ok"
	jobExecutionWarning  = "warning" // succeeded with a failed step
	jobExecutionError    = "error"
	jobExecutionCanceled = "canceled"
)

var jobExecutionStatuses = []string{
	jobExecutionUnknown,
	jobExecutionOK,
	jobExecutionWarning,
	jobExecutionError,
	jobExecutionCanceled,
}

func jobExecutionStatusField(status string) string { return "status_" + status }

type agentJob struct {
	name    string
	enabled bool
}

// jobExecutions holds the execution data by job ID. A nil map means the data could not be
// read; a job missing from a map has never finished (last) or is idle (current).
type jobExecutions struct {
	last    map[string]lastExecution
	current map[string]int64 // seconds
}

// jobAccess tells which optional job tables the login can read.
type jobAccess struct {
	history  bool
	activity bool
}

type lastExecution struct {
	status   string
	duration int64         // seconds
	age      sql.NullInt64 // seconds
}

// collectJobs writes the SQL Server Agent jobs.
//
// Job charts are removed after one cycle without data. A job that an unreadable or partial
// inventory does not show is therefore written as a gap, until a complete one confirms that
// it is gone. Disabling a job takes effect immediately.
func (c *Collector) collectJobs(ctx context.Context) error {
	jobs, complete := make(map[string]agentJob), false
	access, err := c.queryJobAccess(ctx)
	if err == nil {
		jobs, complete, err = c.queryJobInventory(ctx)
	}
	if err != nil {
		// Many logins have no access to msdb, so one message is enough.
		c.Limit("mssql:sql-agent-jobs-query-failed", 1, 0).
			Warningf("job metrics will be unavailable: %v", err)
	}

	var executions jobExecutions
	for _, job := range jobs {
		if c.chartsExecutions(job) {
			executions = c.queryJobExecutions(ctx, access)
			break
		}
	}
	for id, job := range jobs {
		c.writeJob(job, job.statusFields(), executions.fields(id))
	}
	if !complete {
		for id, job := range c.agentJobs {
			if _, ok := jobs[id]; !ok {
				c.missJob(id, job)
				jobs[id] = job
			}
		}
	}
	c.agentJobs = jobs
	return nil
}

func (c *Collector) missJobs() {
	for id, job := range c.agentJobs {
		c.missJob(id, job)
	}
}

func (c *Collector) missJob(id string, job agentJob) {
	c.writeJob(job, map[string]float64{"enabled": math.NaN(), "disabled": math.NaN()}, jobExecutions{}.fields(id))
}

func (c *Collector) chartsExecutions(job agentJob) bool { return job.enabled || c.CollectDisabledJobs }

func (c *Collector) writeJob(job agentJob, status, execution map[string]float64) {
	labels := c.metrics.jobLabels(job.name)
	c.metrics.job.status.ObserveFields(status, labels)
	if c.chartsExecutions(job) {
		c.metrics.job.execution.ObserveFields(execution, labels)
	}
}

func (j agentJob) statusFields() map[string]float64 {
	if j.enabled {
		return map[string]float64{"enabled": 1, "disabled": 0}
	}
	return map[string]float64{"enabled": 0, "disabled": 1}
}

// fields returns the execution metrics of a job, with NaN for the values that are unknown.
func (e jobExecutions) fields(id string) map[string]float64 {
	fields := map[string]float64{"duration": math.NaN(), "age": math.NaN(), "current_time": math.NaN()}
	for _, status := range jobExecutionStatuses {
		fields[jobExecutionStatusField(status)] = math.NaN()
	}

	if e.last != nil {
		last, finished := e.last[id]
		if finished {
			fields["duration"] = float64(last.duration)
		} else {
			last.status = jobExecutionUnknown
		}
		if last.age.Valid {
			fields["age"] = float64(last.age.Int64)
		}
		for _, status := range jobExecutionStatuses {
			fields[jobExecutionStatusField(status)] = 0
		}
		fields[jobExecutionStatusField(last.status)] = 1
	}
	if e.current != nil {
		fields["current_time"] = float64(e.current[id])
	}
	return fields
}

// queryJobAccess returns an error when the login cannot read the jobs.
func (c *Collector) queryJobAccess(ctx context.Context) (jobAccess, error) {
	var jobs bool
	var access jobAccess
	err := c.queryRow(ctx, queryJobAccess, "SQL Server Agent permissions", &jobs, &access.history, &access.activity)
	if err == nil && !jobs {
		err = errors.New("the login has no SELECT permission on msdb.dbo.sysjobs")
	}
	return access, err
}

// queryJobInventory returns the jobs by ID and whether the inventory is complete. The map is
// never nil, and it is empty when the query fails.
func (c *Collector) queryJobInventory(ctx context.Context) (map[string]agentJob, bool, error) {
	jobs := make(map[string]agentJob)
	complete := true
	err := c.queryRows(ctx, queryJobs, "SQL Server Agent jobs", func(rows *sql.Rows) error {
		var id, name string
		var enabled int64
		err := rows.Scan(&id, &name, &enabled)
		id, name = normalizeJobID(id), strings.TrimSpace(name)
		if err == nil && (id == "" || name == "") {
			err = errors.New("job without an ID or a name")
		}
		if err != nil {
			complete = false
			return err
		}
		jobs[id] = agentJob{
			name:    name,
			enabled: enabled == 1,
		}
		return nil
	})
	if err != nil {
		return make(map[string]agentJob), false, err
	}
	return jobs, complete, nil
}

func (c *Collector) queryJobExecutions(ctx context.Context, access jobAccess) jobExecutions {
	lastQuery, currentQuery := queryJobLastExecutions, queryJobCurrentExecutions
	if c.CollectDisabledJobs {
		lastQuery, currentQuery = queryJobLastExecutionsAll, queryJobCurrentExecutionsAll
	}

	var executions jobExecutions
	var err error
	if access.activity {
		if executions.current, err = c.queryCurrentExecutions(ctx, currentQuery); err != nil {
			c.Debugf("job activity is unavailable: %v", err)
		}
	}
	// The history can be large, and its query needs a memory grant. After a timeout there is no connection for more.
	if access.history {
		if executions.last, err = c.queryLastExecutions(ctx, lastQuery); err != nil {
			c.Debugf("job execution history is unavailable: %v", err)
		}
	}
	return executions
}

func (c *Collector) queryLastExecutions(ctx context.Context, query string) (map[string]lastExecution, error) {
	executions := make(map[string]lastExecution)
	err := c.queryRows(ctx, query, "job last executions", func(rows *sql.Rows) error {
		var id string
		var runStatus, failedStep int64
		var last lastExecution
		if err := rows.Scan(&id, &runStatus, &last.duration, &last.age, &failedStep); err != nil {
			return err
		}
		last.status = jobExecutionStatus(runStatus, failedStep != 0)
		executions[normalizeJobID(id)] = last
		return nil
	})
	if err != nil {
		return nil, err
	}
	return executions, nil
}

func (c *Collector) queryCurrentExecutions(ctx context.Context, query string) (map[string]int64, error) {
	executions := make(map[string]int64)
	err := c.queryRows(ctx, query, "job current executions", func(rows *sql.Rows) error {
		var id string
		var seconds int64
		if err := rows.Scan(&id, &seconds); err != nil {
			return err
		}
		executions[normalizeJobID(id)] = seconds
		return nil
	})
	if err != nil {
		return nil, err
	}
	return executions, nil
}

func jobExecutionStatus(runStatus int64, failedStep bool) string {
	switch runStatus {
	case runStatusFailed:
		return jobExecutionError
	case runStatusSucceeded:
		if failedStep {
			return jobExecutionWarning
		}
		return jobExecutionOK
	case runStatusCanceled:
		return jobExecutionCanceled
	default:
		return jobExecutionUnknown
	}
}

func normalizeJobID(id string) string { return strings.ToLower(strings.TrimSpace(id)) }
