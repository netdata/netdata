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

// Writer writes trap entries to one job's journal. It keeps the trap writer error values of the output contract.
type Writer struct {
	w *eventjournal.Writer[*model.TrapEntry]
}

var (
	_ output.Writer             = (*Writer)(nil)
	_ output.BinaryFieldCounter = (*Writer)(nil)
)

// Prepare opens the job's journal in dir; the returned writer is not started.
func Prepare(ctx context.Context, dir string, policy eventjournal.Policy, host eventjournal.Host, opts Options) (*Writer, error) {
	return prepare(ctx, dir, policy, host, opts, 0)
}

func prepare(
	ctx context.Context,
	dir string,
	policy eventjournal.Policy,
	host eventjournal.Host,
	opts Options,
	capacity int,
) (*Writer, error) {
	report := opts.Report
	w, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[*model.TrapEntry]{
		Dir:            dir,
		Source:         source,
		Policy:         policy,
		RetentionScope: eventjournal.MachineRetention,
		Host:           host,
		Encoder:        &hotSerializer{},
		QueueCapacity:  capacity,
		Name:           writerName,
		OnFailure: func(err error) {
			report.Report(output.Outcome{
				Backend:       output.BackendJournal,
				Stage:         output.StageWorker,
				Err:           writerError(err),
				Authoritative: true,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	return &Writer{
		w: w,
	}, nil
}

func (tw *Writer) Start() error {
	return writerError(tw.w.Start())
}

func (tw *Writer) Write(entry *model.TrapEntry) error {
	return writerError(tw.w.Write(entry))
}

func (tw *Writer) Flush() error {
	return writerError(tw.w.Flush())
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
	case eventjournal.ErrNotStarted:
		return output.ErrNotStarted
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
