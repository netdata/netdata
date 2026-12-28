// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/catalog"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/dedup"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/journal"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/otlp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/profilemetrics"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/receiver"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/telemetry"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	writeFailureJournal = telemetry.ErrorJournalWriteFailed
	writeFailureOTLP    = telemetry.ErrorOTLPExportFailed
)

type Job struct {
	policy Policy
	deps   Dependencies

	receiver         *receiver.Receiver
	writer           output.Writer
	journalHost      eventjournal.Host
	profileLease     *catalog.Lease
	profileIndex     *catalog.Epoch
	telemetry        *telemetry.Job
	deduper          *dedup.Deduper
	dedupKeyVarbinds []string
	packetSequence   atomic.Uint64
	profileMetrics   *profilemetrics.Runtime
	writeFailureDim  telemetry.ErrorKind
	journalActivity  JournalActivityLease
	otlpWriter       *otlp.Writer

	cleanupOnce sync.Once
}

func New(policy Policy, deps Dependencies) *Job {
	if deps.Catalog == nil {
		panic("snmp_traps jobruntime requires a profile catalog")
	}
	if deps.HostIdentity == nil {
		panic("snmp_traps jobruntime requires host identity")
	}
	if deps.Enricher == nil {
		panic("snmp_traps jobruntime requires enrichment")
	}
	if deps.Telemetry == nil {
		panic("snmp_traps jobruntime requires telemetry")
	}
	if deps.JournalActivity == nil {
		panic("snmp_traps jobruntime requires journal activity")
	}
	return &Job{policy: policy, deps: deps}
}

// Prepare compiles the candidate's charts and probes OTLP without opening a
// journal, binding sockets or writing SNMP engine state.
func (j *Job) Prepare(ctx context.Context) error {
	lease, err := j.deps.Catalog.Acquire()
	if err != nil {
		return configError(err)
	}
	prepared := false
	defer func() {
		if !prepared {
			lease.Close()
		}
	}()

	idx := lease.Epoch()
	if idx == nil {
		return configError(errors.New("profile index not available"))
	}
	metricRuntime, err := profilemetrics.New(j.policy.profileMetrics, idx, profilemetrics.Options{
		BaseChartTemplateYAML: j.policy.baseChartTemplateYAML,
	})
	if err != nil {
		return configError(err)
	}
	if err := j.policy.receiver.ValidateV3Credentials(); err != nil {
		return configError(err)
	}
	if j.policy.journalEnabled {
		if err := journal.ValidateLogRoot(); err != nil {
			return startupError(err)
		}
	}
	if j.policy.otlpEnabled {
		j.warnPlaintextOTLP()
		writer, err := otlp.Prepare(ctx, j.policy.jobName, j.policy.otlp, otlp.Options{
			Authoritative:    !j.policy.journalEnabled,
			Report:           j.reportOutput,
			ReportShutdown:   j.reportOTLPShutdown,
			ReportDiagnostic: j.reportOTLPDiagnostic,
		})
		if err != nil {
			return startupError(err)
		}
		j.otlpWriter = writer
	}

	j.profileLease = lease
	j.profileIndex = idx
	j.profileMetrics = metricRuntime
	prepared = true
	return nil
}

// Start acquires the active resources after the predecessor has finished cleanup.
func (j *Job) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	prepared := preparedOutputs{otlp: j.otlpWriter}
	recv := receiver.New(j.policy.receiver, func(event receiver.Event) {
		j.handleReceiverEvent(j.telemetry, event)
	})
	activated := false
	defer func() {
		if !activated {
			recv.Close()
			recv.RollbackPreparedState()
			prepared.close()
			j.otlpWriter = nil
			if j.telemetry != nil {
				j.telemetry.Detach()
				j.telemetry = nil
			}
		}
	}()

	bindEvents, err := recv.Bind()
	if err != nil {
		return startupError(err)
	}
	j.telemetry = j.attachTelemetry(bindEvents) // The open journal can already report an outcome.
	if err := j.openJournal(ctx, &prepared); err != nil {
		return startupError(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if j.policy.receiver.V3Enabled() {
		if j.deps.EngineStateRoot == nil {
			return startupError(errors.New("SNMP engine state root is not configured"))
		}
		if err := recv.PrepareV3(j.deps.EngineStateRoot(), j.policy.jobName); err != nil {
			if receiver.IsConfigPreparationError(err) {
				return configError(err)
			}
			return startupError(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if j.profileMetrics != nil {
		j.profileMetrics.SetSourceHashSalt(j.sourceHashSalt())
	}
	if err := prepared.start(); err != nil {
		return startupError(err)
	}
	writer, writeFailureDim := prepared.coordinator(j.reportOutput)
	deduper := newDeduper(j.policy.jobName, j.policy.dedup, j.profileIndex, writer, j.telemetry, writeFailureDim, func() int64 {
		return j.monotonicUsecWith(prepared.journalHost)
	})

	j.receiver = recv
	j.writer = writer
	j.journalHost = prepared.journalHost
	j.deduper = deduper
	j.dedupKeyVarbinds = j.policy.dedup.KeyVarbinds()
	j.writeFailureDim = writeFailureDim
	if prepared.journal != nil {
		j.journalActivity = j.deps.JournalActivity.Acquire()
	}
	recv.CommitPreparedState()
	activated = true // Cleanup owns the active resources from here.
	if deduper != nil {
		deduper.Start()
	}
	recv.Start(j.handleDatagram)
	return nil
}

func (j *Job) reportOTLPShutdown(summary otlp.ShutdownSummary) {
	// Keep the counters visible when the job uses secret references. Job
	// identity is already a structured attribute on the collector logger.
	loss := fmt.Errorf("SNMP trap OTLP shutdown rejected=%d unsent=%d unconfirmed=%d",
		summary.Rejected, summary.Unsent, summary.Unconfirmed)
	j.deps.Log.warningf("%v", dyncfg.NewPublicError(loss.Error(), loss))
}

func (j *Job) reportOutput(outcome output.Outcome) {
	j.handleOutputOutcome(j.telemetry, outcome)
}

func (j *Job) reportOTLPDiagnostic(rejected uint64) {
	diagnostic := fmt.Errorf("SNMP trap OTLP collector supplied a diagnostic (rejected %d log records). See collector logs for details", rejected)
	j.deps.Log.warnLimited("snmp_traps:otlp_diagnostic:"+j.policy.jobName, time.Minute,
		"%v", dyncfg.NewPublicError(diagnostic.Error(), diagnostic))
}

func (j *Job) Collect(store metrix.CollectorStore) error {
	if j.receiver == nil || !j.receiver.Ready() {
		return errors.New("receiver not ready")
	}
	j.receiver.Sweep(time.Now())
	if j.telemetry != nil {
		if counter, ok := j.writer.(output.BinaryFieldCounter); ok {
			j.telemetry.SetBinaryEncoded(counter.BinaryEncodedFields())
		}
		j.telemetry.Collect(store)
	}
	if j.profileMetrics != nil {
		j.profileMetrics.Collect(store, j.policy.jobName)
	}
	return nil
}

func (j *Job) ChartTemplateYAML() string {
	if j != nil && j.profileMetrics != nil {
		return j.profileMetrics.ChartTemplateYAML()
	}
	return ""
}

func (j *Job) Cleanup() {
	if j == nil {
		return
	}
	j.cleanupOnce.Do(func() {
		if j.receiver != nil {
			j.receiver.Close()
			j.receiver = nil
		}
		if j.deduper != nil {
			j.deduper.Close()
			j.deduper = nil
		}
		j.dedupKeyVarbinds = nil
		if j.otlpWriter != nil {
			j.otlpWriter.BeginShutdown()
		}
		if j.writer != nil {
			_ = j.writer.Close()
			j.writer = nil
		} else if j.otlpWriter != nil {
			_ = j.otlpWriter.Close()
		}
		j.otlpWriter = nil
		j.journalHost = nil
		if j.profileLease != nil {
			j.profileLease.Close()
			j.profileLease = nil
			j.profileIndex = nil
		}
		if j.journalActivity != nil {
			j.journalActivity.Close()
			j.journalActivity = nil
		}
		if j.telemetry != nil {
			j.telemetry.Detach()
			j.telemetry = nil
		}
		j.profileMetrics = nil
		j.writeFailureDim = ""
	})
}

func (j *Job) sourceHashSalt() string {
	if provider, err := j.deps.HostIdentity.CachedFallback(); err == nil {
		return "machine-id:" + provider.MachineID().String()
	}
	return "netdata-agent"
}

func (j *Job) monotonicUsecWith(provider eventjournal.Host) int64 {
	if provider != nil {
		return int64(provider.MonotonicUsec())
	}
	provider, err := j.deps.HostIdentity.CachedFallback()
	if err != nil {
		return 0
	}
	return int64(provider.MonotonicUsec())
}
