// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package as400

import (
	"context"
	"fmt"
	"math"
	"strings"
)

// collectActiveJobs collects metrics for explicitly configured active jobs
func (a *Collector) collectActiveJobs(ctx context.Context) error {
	return a.collectActiveJobsWithQuery(ctx, a.doQuery)
}

func (a *Collector) collectActiveJobsWithQuery(
	ctx context.Context,
	runQuery func(context.Context, string, string, func(column, value string, lineEnd bool)) error,
) error {
	if len(a.activeJobTargets) == 0 {
		return nil
	}
	if !a.CollectActiveJobs.IsEnabled() {
		return nil
	}

	var firstErr error

	for _, target := range a.activeJobTargets {
		key := target.ID()
		storedMeta := a.getActiveJobMetrics(key)
		meta := *storedMeta
		meta.qualifiedName = key
		meta.jobNumber = target.Number
		meta.jobUser = target.User
		meta.jobName = target.Name

		metrics := activeJobInstanceMetrics{}
		matchedRows := 0

		queryName := fmt.Sprintf("active_job_%s_%s_%s", target.Number, target.User, target.Name)
		query := buildActiveJobQuery(target)

		err := runQuery(ctx, queryName, query, func(column, value string, lineEnd bool) {
			switch column {
			case "JOB_NAME":
				qualified := strings.TrimSpace(value)
				if qualified != "" {
					meta.qualifiedName = qualified
				}
			case "JOB_USER":
				user := strings.TrimSpace(value)
				if user != "" {
					meta.jobUser = strings.ToUpper(user)
				}
			case "JOB_NUMBER":
				number := strings.TrimSpace(value)
				if number != "" {
					meta.jobNumber = number
				}
			case "JOB_STATUS":
				meta.jobStatus = strings.TrimSpace(value)
			case "SUBSYSTEM":
				meta.subsystem = strings.TrimSpace(value)
			case "JOB_TYPE":
				meta.jobType = strings.TrimSpace(value)
			case "ELAPSED_CPU_TIME":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.ElapsedCPUTime = v
				}
			case "ELAPSED_TIME":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.ElapsedTime = v
				}
			case "TEMPORARY_STORAGE":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.TemporaryStorage = v / 1024 // Convert KB to MB
				}
			case "CPU_PERCENTAGE":
				if f, ok := a.parseFloat64Value(value); ok {
					metrics.CPUPercentage = int64(math.Round(f * float64(precision)))
				}
			case "ELAPSED_INTERACTIVE_TRANSACTIONS":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.ElapsedInteractiveTransactions = v
				}
			case "ELAPSED_TOTAL_DISK_IO_COUNT":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.ElapsedDiskIO = v
				}
			case "THREAD_COUNT":
				if v, ok := a.parseInt64Value(value, 1); ok {
					metrics.ThreadCount = v
				}
			}

			if lineEnd {
				matchedRows++
			}
		})

		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("active job %s: %w", key, err)
			}
			continue
		}

		if target.Number == "*" && matchedRows > 1 {
			a.logOnce("active_job_ambiguous_"+key, "active job %s matched %d jobs; skipping metrics", key, matchedRows)
			continue
		}

		if matchedRows == 0 {
			meta.jobStatus = "NOT FOUND"
			meta.subsystem = ""
			meta.jobType = ""
			metrics = activeJobInstanceMetrics{}
		}

		if target.Number == "*" {
			meta.qualifiedName = target.User + "/" + target.Name
		}
		*storedMeta = meta
		a.mx.activeJobs[key] = metrics
	}

	return firstErr
}
