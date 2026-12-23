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

var openJournalWriter = (*journal.Writer).Open // replaced by tests that make the disk fail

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
	err = openJournalWriter(prepared.journal, ctx)
	if eventjournal.IsStorageFailure(err) {
		// The journal tries again by itself. A job that fails to start does not, unless autodetection_retry is set.
		j.deps.Log.warningf(
			"SNMP trap journal of job %q cannot record traps until the disk works again or has free space: %v",
			j.policy.jobName,
			err,
		)
		return nil
	}
	return err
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
