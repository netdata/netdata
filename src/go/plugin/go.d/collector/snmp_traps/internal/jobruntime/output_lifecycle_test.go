// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/dedup"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/telemetry"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cleanupOrderWriter struct {
	order   []string
	entries []*model.TrapEntry
}

func (w *cleanupOrderWriter) Write(entry *model.TrapEntry) error {
	w.entries = append(w.entries, entry)
	if entry.ReportType == model.ReportTypeDedupSummary {
		w.order = append(w.order, "summary")
	}
	return nil
}

func (w *cleanupOrderWriter) Close() error {
	w.order = append(w.order, "close")
	return nil
}

func TestPreparedOutputsStartWithoutOTLP(t *testing.T) {
	prepared := &preparedOutputs{}
	require.NoError(t, prepared.start())
}

// logRecorder keeps the rendered log lines of a job, and the keys of its limited lines.
type logRecorder struct {
	lines []string
	keys  []string
}

func (r *logRecorder) logger() Logger {
	return Logger{
		Warningf: func(format string, args ...any) { r.lines = append(r.lines, fmt.Sprintf(format, args...)) },
		WarnLimited: func(key string, _ time.Duration, format string, args ...any) {
			r.keys = append(r.keys, key)
			r.lines = append(r.lines, fmt.Sprintf(format, args...))
		},
	}
}

// Nothing starts the job again when its start fails, so it would never record traps after a full disk.
func TestJobStartsOnFullDisk(t *testing.T) {
	diskFull := error(syscall.ENOSPC)
	if runtime.GOOS == "windows" {
		diskFull = syscall.Errno(112) // ERROR_DISK_FULL
	}
	var log logRecorder
	job := &Job{policy: NewPolicy(PolicyConfig{JobName: "local"}), deps: Dependencies{Log: log.logger()}}

	require.NoError(t, job.checkJournalOpen(nil))
	assert.Empty(t, log.lines)
	require.NoError(t, job.checkJournalOpen(fmt.Errorf("create journal: %w", &fs.PathError{Op: "write", Path: "x", Err: diskFull})))
	require.Len(t, log.lines, 1)
	assert.Contains(t, log.lines[0], `SNMP trap journal of job "local" cannot record traps until there is free disk space: create journal`)

	assert.ErrorIs(t, job.checkJournalOpen(eventjournal.ErrStreamBusy), eventjournal.ErrStreamBusy)
	assert.ErrorIs(t, job.checkJournalOpen(fs.ErrPermission), fs.ErrPermission)
	assert.Len(t, log.lines, 1)
}

func TestReportWriteFailure(t *testing.T) {
	errDisk := errors.New("disk is full")
	tests := map[string]struct {
		err       error
		dim       telemetry.ErrorKind
		wantLines []string
	}{
		"journal does not record": {
			err:       errDisk,
			dim:       writeFailureJournal,
			wantLines: []string{`SNMP trap journal of job "local" does not record traps: disk is full`},
		},
		"queue is full":  {err: output.ErrQueueFull, dim: writeFailureJournal},
		"job stops":      {err: output.ErrClosed, dim: writeFailureJournal},
		"no journal job": {err: errDisk, dim: writeFailureOTLP},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var log logRecorder
			job := &Job{
				policy:          NewPolicy(PolicyConfig{JobName: "local"}),
				deps:            Dependencies{Log: log.logger()},
				writeFailureDim: test.dim,
			}
			job.reportWriteFailure(test.err)
			assert.Equal(t, test.wantLines, log.lines)
			assert.Len(t, log.keys, len(test.wantLines), "the line is limited")
		})
	}
}

func TestHandleOutputOutcomePreservesBackendAuthorityMetrics(t *testing.T) {
	job := &Job{policy: NewPolicy(PolicyConfig{JobName: "local"})}
	metrics := newTestJobTelemetry(t, "local", false)

	job.handleOutputOutcome(metrics, output.Outcome{
		Backend: output.BackendOTLP, Stage: output.StageEnqueue, FailedEntries: 2,
	})
	assertJobMetric(t, metrics, "local", "snmp_trap_errors_otlp_export_failed", 2)
	assertJobMetric(t, metrics, "local", "snmp_trap_pipeline_write_failed", 0)

	job.handleOutputOutcome(metrics, output.Outcome{
		Backend: output.BackendOTLP, Stage: output.StageExport, FailedEntries: 3, Authoritative: true,
	})
	assertJobMetric(t, metrics, "local", "snmp_trap_errors_otlp_export_failed", 5)
	assertJobMetric(t, metrics, "local", "snmp_trap_pipeline_write_failed", 3)
}

func TestJobCleanupWritesFinalDedupSummaryBeforeClosingOutput(t *testing.T) {
	const jobName = "cleanup-order"
	policy, err := dedup.Normalize(dedup.Config{Enabled: true, WindowSec: 3600})
	require.NoError(t, err)
	metrics := newTestJobTelemetry(t, jobName, true)
	writer := &cleanupOrderWriter{}
	d := newDeduper(jobName, policy, nil, writer, metrics, writeFailureJournal, nil)
	d.Start()
	entry := &model.TrapEntry{SourceIP: "198.51.100.10", TrapOID: "1.3.6.1.6.3.1.1.5.3"}
	_, decision := d.Admit(entry, nil)
	require.Equal(t, dedup.DecisionAdmit, decision)
	_, decision = d.Admit(entry, nil)
	require.Equal(t, dedup.DecisionSuppress, decision)

	c := &Job{
		policy:    NewPolicy(PolicyConfig{JobName: jobName}),
		writer:    writer,
		telemetry: metrics,
		deduper:   d,
	}
	c.Cleanup()

	assert.Equal(t, []string{"summary", "close"}, writer.order)
	require.Len(t, writer.entries, 1)
	summary := writer.entries[0]
	assert.Equal(t, jobName, summary.JobName)
	assert.Equal(t, model.ReportTypeDedupSummary, summary.ReportType)
	assert.Equal(t, model.Severity("info"), summary.Severity)
	assert.Positive(t, summary.ReceivedRealtimeUsec)
	assert.Zero(t, summary.ReceivedMonotonicUsec)
	require.NotNil(t, summary.SummaryCounts)
	assert.Equal(t, int64(1), summary.SummaryCounts.TotalSuppressed)
	assert.Equal(t, int64(1), summary.SummaryCounts.Fingerprints)
	assert.Equal(t, int64(3600), summary.SummaryCounts.PeriodSec)
}

func TestFinalDedupSummaryWriteFailureOnlyRecordsBackendError(t *testing.T) {
	const jobName = "summary-write-failure"
	policy, err := dedup.Normalize(dedup.Config{Enabled: true, WindowSec: 3600})
	require.NoError(t, err)
	metrics := newTestJobTelemetry(t, jobName, true)
	writer := &mockTrapWriter{err: errors.New("write failed")}
	d := newDeduper(jobName, policy, nil, writer, metrics, writeFailureJournal, nil)
	d.Start()
	entry := &model.TrapEntry{SourceIP: "198.51.100.10", TrapOID: "1.3.6.1.6.3.1.1.5.3"}
	d.Admit(entry, nil)
	d.Admit(entry, nil)

	c := &Job{policy: NewPolicy(PolicyConfig{JobName: jobName}), writer: writer, telemetry: metrics, deduper: d}
	c.Cleanup()

	assertJobMetric(t, metrics, jobName, "snmp_trap_errors_journal_write_failed", 1)
	assertJobMetric(t, metrics, jobName, "snmp_trap_pipeline_write_failed", 0)
	assertJobMetric(t, metrics, jobName, "snmp_trap_pipeline_committed", 0)
	assertJobMetric(t, metrics, jobName, "snmp_trap_events_unknown", 0)
	assertJobMetric(t, metrics, jobName, "snmp_trap_severity_info", 0)
}
