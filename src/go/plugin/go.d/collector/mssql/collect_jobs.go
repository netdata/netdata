// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	logKeySQLAgentJobsQueryFailed = "mssql:sql-agent-jobs-query-failed"
)

const (
	sqlAgentJobRunStatusFailed    = 0
	sqlAgentJobRunStatusSucceeded = 1
	sqlAgentJobRunStatusCanceled  = 3
)

const (
	jobLastExecutionStatusUnknown  = "unknown"
	jobLastExecutionStatusOK       = "ok"
	jobLastExecutionStatusWarning  = "warning"
	jobLastExecutionStatusError    = "error"
	jobLastExecutionStatusCanceled = "canceled"
)

var jobLastExecutionStatusNames = []string{
	jobLastExecutionStatusUnknown,
	jobLastExecutionStatusOK,
	jobLastExecutionStatusWarning,
	jobLastExecutionStatusError,
	jobLastExecutionStatusCanceled,
}

type sqlAgentJob struct {
	name    string
	enabled bool
}

type sqlAgentJobLastExecution struct {
	runStatus       int64
	durationSeconds int64
	ageSeconds      sql.NullInt64
	hasFailedStep   bool
}

// SQL Agent charts expire after one missed poll. Keep unobserved jobs as gaps until a complete
// inventory confirms removal. An observed disablement takes effect even in a partial inventory.
func (c *Collector) collectJobStatus(ctx context.Context) map[string]sqlAgentJob {
	jobs, complete, err := c.querySQLAgentJobs(ctx)
	if err != nil {
		c.Limit(logKeySQLAgentJobsQueryFailed, 1, 0).
			Warningf("SQL Server Agent jobs query failed; job metrics will be unavailable: %v", err)
	}
	var history map[string]sqlAgentJobLastExecution
	var running map[string]float64
	for _, job := range jobs {
		if job.enabled || c.CollectDisabledJobs {
			history = c.querySQLAgentJobLastExecutions(ctx)
			running = c.querySQLAgentJobCurrentExecutions(ctx)
			break
		}
	}
	for id, job := range jobs {
		c.writeJob(id, job, true, history, running)
	}
	if complete {
		return jobs
	}
	if jobs == nil {
		jobs = make(map[string]sqlAgentJob, len(c.jobs))
	}
	for id, job := range c.jobs {
		if _, ok := jobs[id]; !ok {
			c.writeJob(id, job, false, nil, nil)
			jobs[id] = job
		}
	}
	return jobs
}

func (c *Collector) writeJob(
	id string,
	job sqlAgentJob,
	observed bool,
	history map[string]sqlAgentJobLastExecution,
	running map[string]float64,
) {
	labels := c.metrics.meter.LabelSet(metrix.Label{Key: "job_name", Value: job.name})
	enabled, disabled := math.NaN(), math.NaN()
	if observed {
		enabled, disabled = 0, 1
		if job.enabled {
			enabled, disabled = 1, 0
		}
	}
	c.metrics.job.ObserveFields(map[string]float64{"enabled": enabled, "disabled": disabled}, labels)
	if !job.enabled && !c.CollectDisabledJobs {
		return
	}
	fields := map[string]float64{"duration": math.NaN(), "age": math.NaN(), "current_time": math.NaN()}
	// A successful lookup without a history row means "unknown". A failed lookup leaves a gap.
	for _, name := range jobLastExecutionStatusNames {
		if history == nil {
			fields["status_"+name] = math.NaN()
		} else {
			fields["status_"+name] = 0
		}
	}
	if history != nil {
		status := jobLastExecutionStatusUnknown
		if exec, ok := history[id]; ok {
			status = exec.status()
			fields["duration"] = float64(exec.durationSeconds)
			if exec.ageSeconds.Valid {
				fields["age"] = float64(exec.ageSeconds.Int64)
			}
		}
		fields["status_"+status] = 1
	}
	// A successful activity query only lists running jobs. An absent job is idle.
	if running != nil {
		fields["current_time"] = running[id]
	}
	c.metrics.jobExecution.ObserveFields(fields, labels)
}

func (e sqlAgentJobLastExecution) status() string {
	switch e.runStatus {
	case sqlAgentJobRunStatusFailed:
		return jobLastExecutionStatusError
	case sqlAgentJobRunStatusSucceeded:
		if e.hasFailedStep {
			return jobLastExecutionStatusWarning
		}
		return jobLastExecutionStatusOK
	case sqlAgentJobRunStatusCanceled:
		return jobLastExecutionStatusCanceled
	default:
		return jobLastExecutionStatusUnknown
	}
}

func (c *Collector) querySQLAgentJobs(ctx context.Context) (map[string]sqlAgentJob, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryJobs)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	jobs := make(map[string]sqlAgentJob)
	var scanFailed bool
	for rows.Next() {
		var jobID, jobName string
		var enabled int64
		if err := rows.Scan(&jobID, &jobName, &enabled); err != nil {
			c.Debugf("jobs row scan failed: %v", err)
			scanFailed = true
			continue
		}

		jobID = strings.TrimSpace(jobID)
		jobName = strings.TrimSpace(jobName)
		if jobID == "" || jobName == "" {
			scanFailed = true
			continue
		}

		jobID = strings.ToLower(jobID)
		jobs[jobID] = sqlAgentJob{
			name:    jobName,
			enabled: enabled == 1,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	return jobs, !scanFailed, nil
}

func (c *Collector) querySQLAgentJobLastExecutions(ctx context.Context) map[string]sqlAgentJobLastExecution {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	query := queryJobLastExecutions
	if c.CollectDisabledJobs {
		query = queryJobLastExecutionsAll
	}
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		c.Debugf("job last executions query failed: %v", err)
		return nil
	}
	defer rows.Close()

	executions := make(map[string]sqlAgentJobLastExecution)
	for rows.Next() {
		var jobID string
		var runStatus, durationSeconds int64
		var ageSeconds sql.NullInt64
		var hasFailedStep int64
		if err := rows.Scan(&jobID, &runStatus, &durationSeconds, &ageSeconds, &hasFailedStep); err != nil {
			c.Debugf("job last executions row scan failed: %v", err)
			continue
		}

		jobID = strings.ToLower(strings.TrimSpace(jobID))
		if jobID == "" {
			continue
		}
		executions[jobID] = sqlAgentJobLastExecution{
			runStatus:       runStatus,
			durationSeconds: durationSeconds,
			ageSeconds:      ageSeconds,
			hasFailedStep:   hasFailedStep != 0,
		}
	}
	if err := rows.Err(); err != nil {
		c.Debugf("job last executions rows failed: %v", err)
		return nil
	}

	return executions
}

func (c *Collector) querySQLAgentJobCurrentExecutions(ctx context.Context) map[string]float64 {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	query := queryJobCurrentExecutions
	if c.CollectDisabledJobs {
		query = queryJobCurrentExecutionsAll
	}
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		c.Debugf("job current executions query failed: %v", err)
		return nil
	}
	defer rows.Close()

	executions := make(map[string]float64)
	for rows.Next() {
		var jobID string
		var seconds int64
		if err := rows.Scan(&jobID, &seconds); err != nil {
			c.Debugf("job current executions row scan failed: %v", err)
			continue
		}

		jobID = strings.ToLower(strings.TrimSpace(jobID))
		if jobID == "" {
			continue
		}
		executions[jobID] = float64(seconds)
	}
	if err := rows.Err(); err != nil {
		c.Debugf("job current executions rows failed: %v", err)
		return nil
	}

	return executions
}
