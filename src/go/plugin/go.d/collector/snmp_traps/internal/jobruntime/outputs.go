// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/journal"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/otlp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/telemetry"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

type preparedOutputs struct {
	journal     *journal.Writer
	otlp        *otlp.Writer
	journalHost eventjournal.Host
}

func (j *Job) openJournal(ctx context.Context, prepared *preparedOutputs) error {
	if !j.policy.journalEnabled {
		return nil
	}
	if err := journal.ValidateLogRoot(); err != nil {
		return err
	}
	host, err := j.deps.HostIdentity.Fresh()
	if err != nil {
		return err
	}
	prepared.journalHost = host
	prepared.journal = journal.New(
		journal.Root(j.policy.jobName),
		j.policy.journal,
		host,
		journal.Options{Report: j.reportOutput},
	)
	return j.checkJournalOpen(prepared.journal.Open(ctx))
}

// checkJournalOpen lets the job start on a full disk. The journal tries again by itself, but a job that fails to start
// does not, unless autodetection_retry is set.
func (j *Job) checkJournalOpen(err error) error {
	if !eventjournal.IsDiskFull(err) {
		return err
	}
	j.deps.Log.warningf("SNMP trap journal of job %q cannot record traps until there is free disk space: %v", j.policy.jobName, err)
	return nil
}

func (p *preparedOutputs) coordinator(report output.OutcomeReporter) (output.Writer, telemetry.ErrorKind) {
	var primary output.Writer
	if p.journal != nil {
		primary = p.journal
	}
	var secondary output.Writer
	if p.otlp != nil {
		secondary = p.otlp
	}
	writeFailure := writeFailureJournal
	if primary == nil {
		writeFailure = writeFailureOTLP
	}
	return output.NewCoordinator(primary, secondary, output.BackendOTLP, report), writeFailure
}

func (p *preparedOutputs) start() error {
	if p.otlp == nil {
		return nil
	}
	return p.otlp.Start()
}

func (p *preparedOutputs) close() {
	if p == nil {
		return
	}
	if p.journal != nil {
		_ = p.journal.Close()
	}
	if p.otlp != nil {
		_ = p.otlp.Close()
	}
}
