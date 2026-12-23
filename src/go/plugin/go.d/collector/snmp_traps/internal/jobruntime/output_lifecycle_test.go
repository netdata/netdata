// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/dedup"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/journal"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/receiver"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/telemetry"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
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

// A temporary storage outage must not delay the listener until a later job start.
func TestJobStartsWithoutWorkingDisk(t *testing.T) {
	diskFull := error(syscall.ENOSPC)
	if runtime.GOOS == "windows" {
		diskFull = syscall.Errno(112) // ERROR_DISK_FULL
	}
	tests := map[string]struct {
		err        error
		wantStarts bool
	}{
		"disk is full": {
			err:        fmt.Errorf("create journal: %w", &fs.PathError{Op: "write", Path: "x", Err: diskFull}),
			wantStarts: true,
		},
		"disk is full, copy on write": {
			err:        fmt.Errorf("open journal: %w", errors.Join(sdkjournal.ErrWriterFailed, errors.New("memory fault"))),
			wantStarts: true,
		},
		"sharing violation on Windows": {
			err:        &fs.PathError{Op: "open", Path: "journal", Err: syscall.Errno(32)}, // ERROR_SHARING_VIOLATION
			wantStarts: runtime.GOOS == "windows",
		},
		"no permission":  {err: fs.ErrPermission},
		"stream is busy": {err: eventjournal.ErrStreamBusy},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			logDir := buildinfo.LogDir
			t.Cleanup(func() { buildinfo.LogDir = logDir })
			buildinfo.LogDir = t.TempDir()
			t.Cleanup(func() { openJournalWriter = (*journal.Writer).Open })
			openJournalWriter = func(*journal.Writer, context.Context) error { return test.err }

			job := newTestJob(NewPolicy(PolicyConfig{
				JobName:        "local",
				JournalEnabled: true,
				Receiver: receiver.NewPolicy(receiver.PolicyConfig{
					Listen:      testListenPlan(t, freeUDPPort(t)),
					Versions:    []string{"v1", "v2c"},
					Communities: []string{"public"},
				}),
			}), nil, nil)
			job.profileIndex = setSingleTestTrap(t, testColdStartTrap("security", "warning", "coldStart"))
			var log logRecorder
			job.deps.Log = log.logger()

			err := job.Start(t.Context())
			if !test.wantStarts {
				require.ErrorIs(t, err, test.err)
				assert.Empty(t, log.lines)
				return
			}
			require.NoError(t, err)
			require.Len(t, log.lines, 1)
			assert.Contains(t, log.lines[0], `SNMP trap journal of job "local" cannot record traps until storage is available`)

			// The next open succeeds.
			packet := readColdStartUDPPacket(t)
			job.handleDatagram(testDatagram(packet.Payload, packet.Peer, nil, nil))
			job.Cleanup()
			files, err := sdkjournal.DirectoryFiles(journal.Root("local"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			reader, err := sdkjournal.OpenFile(files[0])
			require.NoError(t, err)
			assert.EqualValues(t, 1, reader.Header().NEntries())
			require.NoError(t, reader.Close())
		})
	}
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

func TestHandleOutputOutcomeCountsTrapsLostByJournal(t *testing.T) {
	var log logRecorder
	job := &Job{policy: NewPolicy(PolicyConfig{JobName: "local"}), deps: Dependencies{Log: log.logger()}}
	metrics := newTestJobTelemetry(t, "local", false)

	job.handleOutputOutcome(metrics, output.Outcome{
		Backend: output.BackendJournal, Stage: output.StageWorker, FailedEntries: 2,
		Err: errors.New("disk is full"), Authoritative: true,
	})

	assertJobMetric(t, metrics, "local", "snmp_trap_errors_journal_write_failed", 2)
	assertJobMetric(t, metrics, "local", "snmp_trap_pipeline_write_failed", 2)
	want := `SNMP trap journal of job "local" stopped and lost 2 journal record(s): disk is full`
	assert.Equal(t, []string{want}, log.lines)
	assert.Len(t, log.keys, 1, "the line is limited")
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

func TestJournalWorkerFailureCountsOnlyTrapReports(t *testing.T) {
	reports := []model.ReportType{model.ReportTypeTrap, model.ReportTypeDecodeError, model.ReportTypeDedupSummary}
	for _, report := range reports {
		t.Run(string(report), func(t *testing.T) {
			const name = "reports"
			j := newTestV2Job(name, nil, nil, nil)
			var log logRecorder
			j.deps.Log = log.logger()
			writer := journal.New(t.TempDir(), eventjournal.Policy{}, j.journalHost, journal.Options{Report: j.reportOutput})
			require.NoError(t, writer.Open(t.Context()))
			// Fail on the worker, after Write has accepted the entry.
			require.NoError(t, writer.Write(&model.TrapEntry{
				JobName:              name,
				ReportType:           report,
				ReceivedRealtimeUsec: -1,
			}))
			require.ErrorContains(t, writer.Close(), "negative timestamp")
			assertJobMetric(t, j.telemetry, name, "snmp_trap_errors_journal_write_failed", 1)
			var traps float64
			if report == model.ReportTypeTrap {
				traps = 1
			}
			assertJobMetric(t, j.telemetry, name, "snmp_trap_pipeline_write_failed", traps)
		})
	}
}
