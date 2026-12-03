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
	prepared.journal, err = journal.Prepare(
		ctx,
		journal.Root(j.policy.jobName),
		j.policy.journal,
		host,
		journal.Options{Report: j.reportOutput},
	)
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
	var otlpStarter, journalStarter outputStarter
	if p.otlp != nil {
		otlpStarter = p.otlp
	}
	if p.journal != nil {
		journalStarter = p.journal
	}
	return startOutputBackends(otlpStarter, journalStarter)
}

type outputStarter interface {
	Start() error
}

func startOutputBackends(otlpBackend, journalBackend outputStarter) error {
	if otlpBackend != nil {
		if err := otlpBackend.Start(); err != nil {
			return err
		}
	}
	if journalBackend != nil {
		if err := journalBackend.Start(); err != nil {
			return err
		}
	}
	return nil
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
