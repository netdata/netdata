// SPDX-License-Identifier: GPL-3.0-or-later

// Package sessionhistory stores SQL Server samples and the gaps between them.
package sessionhistory

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	// Namespace is the directory of the streams in the Agent log directory.
	Namespace   = "mssql/session-history"
	journalName = "session-history"

	// A sample has about 200 rows, and a job flushes after each. More rows come at once only when a gap is filled.
	queueCapacity = 1000
)

// Store connects the process service to SQL Server's journal format and access policy.
type Store struct {
	*eventjournal.JobStore[*row]
}

// NewStore configures one process service for the MSSQL namespace.
func NewStore(root string, host *eventjournal.HostIdentity) *Store {
	return &Store{
		JobStore: eventjournal.NewJobStore(eventjournal.JobStoreConfig[*row]{
			Root:          root,
			Source:        journalName,
			Host:          host,
			RestrictRoot:  restrictDir,
			DefaultPolicy: DefaultPolicy(),
			QueueCapacity: queueCapacity,
			NewEncoder:    func() eventjournal.Encoder[*row] { return rowEncoder{} },
		}),
	}
}

// Stream adds the typed sample and gap scans to one job's history.
type Stream struct {
	eventjournal.JobStream[*row]
}

func (s *Store) Streams() ([]*Stream, error) {
	histories, err := s.JobStore.Streams()
	if err != nil {
		return nil, err
	}
	streams := make([]*Stream, len(histories))
	for i, history := range histories {
		streams[i] = &Stream{
			JobStream: history,
		}
	}
	return streams, nil
}

// Recorder writes a sample's rows before the marker that makes them visible.
type Recorder struct {
	Stream
	recorder *eventjournal.JobRecorder[*row]
}

func (s *Store) Record(ctx context.Context, job string, policy eventjournal.Policy) (*Recorder, error) {
	r, err := s.JobStore.Record(ctx, job, policy)
	if err != nil {
		return nil, err
	}
	return &Recorder{
		Stream: Stream{
			JobStream: r.Stream,
		},
		recorder: r,
	}, nil
}

func (r *Recorder) Release(ctx context.Context) error      { return r.recorder.Release(ctx) }
func (r *Recorder) Open(ctx context.Context) (bool, error) { return r.recorder.Open(ctx) }
func (r *Recorder) Flush(ctx context.Context) error        { return r.recorder.Flush(ctx) }

// AddSample queues the rows of a sample. The sample is in the history only after Flush. StoredSessions counts the
// sessions that an interrupted write has stored already.
func (r *Recorder) AddSample(ctx context.Context, sample Sample, sessions []Session) error {
	sample.StoredSessions += len(sessions)
	rows := make([]*row, 0, len(sessions)+1)
	for i := range sessions {
		rows = append(rows, &row{
			sample:  &sample,
			session: &sessions[i],
		})
	}
	// Last, because readers ignore the sessions of a sample without it.
	return r.add(ctx, append(rows, &row{
		sample: &sample,
	})...)
}

// AddFailure queues a failed sample.
func (r *Recorder) AddFailure(ctx context.Context, failure Failure) error {
	return r.add(ctx, &row{
		failure: &failure,
	})
}

// AddGap queues a gap.
func (r *Recorder) AddGap(ctx context.Context, gap Gap) error {
	return r.add(ctx, &row{
		gap: &gap,
	})
}

func (r *Recorder) add(ctx context.Context, rows ...*row) error {
	monotonic := int64(r.recorder.MonotonicUsec())
	for _, entry := range rows {
		entry.job, entry.monotonic = r.Job, monotonic
	}
	return r.recorder.Write(ctx, rows...)
}
