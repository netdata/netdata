// SPDX-License-Identifier: GPL-3.0-or-later

package journal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	// DefaultMaxSize is the default retention.max_size of one job's trap journal.
	DefaultMaxSize = uint64(10 * 1000 * 1000 * 1000) // 10 GB

	namespace  = "traps"
	source     = "snmp-traps"
	writerName = "SNMP trap journal"
)

// Root returns the journal directory of one job. The caller MUST validate jobName first; it becomes a filesystem path
// segment.
func Root(jobName string) string {
	return eventjournal.StreamDir(namespace, jobName)
}

// BaseRoot returns the directory that holds every job's trap journal.
func BaseRoot() string {
	return eventjournal.NamespaceDir(namespace)
}

// ValidateLogRoot checks that the Netdata log directory exists. It never creates it.
func ValidateLogRoot() error {
	err := eventjournal.ValidateLogDir()
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%v; direct SNMP trap journals require a usable Netdata log directory", err)
	}
	return err
}

type Options struct {
	Report output.OutcomeReporter
}

// Writer writes trap entries to one job's journal, and goes on by itself after a failure such as a full disk. It keeps
// the trap writer error values of the output contract.
type Writer struct {
	w *eventjournal.SharedWriter[*model.TrapEntry]
}

var (
	_ output.Writer             = (*Writer)(nil)
	_ output.BinaryFieldCounter = (*Writer)(nil)
)

// New returns a writer for the job's journal in dir. It opens nothing: call Open.
func New(dir string, policy eventjournal.Policy, host eventjournal.Host, opts Options) *Writer {
	return newWriter(dir, policy, host, opts, 0)
}

func newWriter(dir string, policy eventjournal.Policy, host eventjournal.Host, opts Options, capacity int) *Writer {
	report := opts.Report
	return &Writer{w: eventjournal.NewSharedWriter(eventjournal.SharedWriterConfig[*model.TrapEntry]{
		Writer: eventjournal.WriterConfig[*model.TrapEntry]{
			Dir:            dir,
			Source:         source,
			Policy:         policy,
			RetentionScope: eventjournal.MachineRetention,
			Encoder:        &hotSerializer{},
			QueueCapacity:  capacity,
			Name:           writerName,
			IsAuxiliary: func(entry *model.TrapEntry) bool {
				return entry != nil &&
					(entry.ReportType == model.ReportTypeDecodeError || entry.ReportType == model.ReportTypeDedupSummary)
			},
			OnFailure: func(err error, lost eventjournal.EntryCounts) {
				report.Report(output.Outcome{
					Backend:         output.BackendJournal,
					Stage:           output.StageWorker,
					FailedEntries:   lost.Total(),
					FailedAuxiliary: lost.Auxiliary,
					Err:             writerError(err),
					Authoritative:   true,
				})
			},
		},
		// The host does not change while the process runs, and the job stamps its traps with the same clock.
		Host: func() (eventjournal.Host, error) { return host, nil },
	})}
}

// Open opens the journal. After an error the writer stays usable: a later Write tries again.
func (tw *Writer) Open(ctx context.Context) error {
	return writerError(tw.w.Open(ctx))
}

// Write queues the entry. It opens the journal again after a failure, at most every 10 seconds, and then takes as long
// as the open does.
func (tw *Writer) Write(entry *model.TrapEntry) error {
	return writerError(tw.w.Write(context.Background(), entry))
}

func (tw *Writer) Close() error {
	return writerError(tw.w.Close())
}

func (tw *Writer) BinaryEncodedFields() uint64 {
	return tw.w.BinaryEncodedFields()
}

// writerError maps the shared writer's state errors to the trap output errors, including inside a joined Close error.
func writerError(err error) error {
	switch err {
	case nil:
		return nil
	case eventjournal.ErrQueueFull:
		return output.ErrQueueFull
	case eventjournal.ErrClosed:
		return output.ErrClosed
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		mapped := make([]error, len(errs))
		for i, e := range errs {
			mapped[i] = writerError(e)
		}
		return errors.Join(mapped...)
	}
	return err
}
