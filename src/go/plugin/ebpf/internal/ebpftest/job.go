// SPDX-License-Identifier: GPL-3.0-or-later

// Package ebpftest drives managed eBPF collector jobs with controlled map reads.
package ebpftest

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/stretchr/testify/require"
)

type ReadResult[S any] struct {
	Snapshot S
	Err      error
}

type Reader[S any] struct {
	ctx     context.Context
	reading chan struct{}
	results chan ReadResult[S]
	closes  atomic.Int32
}

func NewReader[S any](ctx context.Context) *Reader[S] {
	return &Reader[S]{
		ctx:     ctx,
		reading: make(chan struct{}),
		results: make(chan ReadResult[S], 1),
	}
}

func (r *Reader[S]) Read() (S, error) {
	var zero S
	select {
	case r.reading <- struct{}{}:
	case <-r.ctx.Done():
		return zero, r.ctx.Err()
	}
	select {
	case result := <-r.results:
		return result.Snapshot, result.Err
	case <-r.ctx.Done():
		return zero, r.ctx.Err()
	}
}

func (r *Reader[S]) Close()                       { r.closes.Add(1) }
func (r *Reader[S]) CloseCount() int32            { return r.closes.Load() }
func (r *Reader[S]) Respond(result ReadResult[S]) { r.results <- result }

// WaitForAttach lets a test pause native acquisition until it is ready or the test ends.
func WaitForAttach[R any](ctx context.Context, reader R, started chan<- struct{}, release <-chan struct{}) (R, error) {
	close(started)
	select {
	case <-release:
		return reader, nil
	case <-ctx.Done():
		var zero R
		return zero, ctx.Err()
	}
}

type jobOutput chan string

func (out jobOutput) Write(p []byte) (int, error) {
	out <- string(p)
	return len(p), nil
}

type Job[S any] struct {
	Run    *jobruntime.ManagedRun
	Done   chan struct{}
	Output <-chan string

	t       *testing.T
	job     *jobruntime.JobV2
	tick    int
	started bool
	cleaned bool
}

// NewJob runs preflight. Start begins the managed run separately.
func NewJob[S any](t *testing.T, name string, collector collectorapi.CollectorV2, updateEvery int) *Job[S] {
	t.Helper()
	out := make(jobOutput, 8)
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName:  "ebpf-dev",
		Name:        name,
		ModuleName:  name,
		FullName:    name,
		Module:      collector,
		Out:         out,
		UpdateEvery: updateEvery,
	})
	j := &Job[S]{
		Run:    jobruntime.NewManagedRun(t.Context(), nil),
		Done:   make(chan struct{}),
		Output: out,
		t:      t,
		job:    job,
		tick:   updateEvery,
	}
	t.Cleanup(j.Cleanup)
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	return j
}

func (j *Job[S]) Start() {
	j.started = true
	go func() {
		defer close(j.Done)
		j.job.StartManaged(j.Run)
	}()
}

func (j *Job[S]) Cleanup() {
	j.t.Helper()
	if j.cleaned {
		return
	}
	j.cleaned = true
	if j.started {
		j.Run.Stop(nil)
		Receive(j.t, j.Done)
	}
	j.job.Cleanup()
}

func (j *Job[S]) BeginCollection(reader *Reader[S]) {
	j.t.Helper()
	require.Eventually(j.t, func() bool {
		select {
		case <-reader.reading:
			return true
		default:
			j.job.Tick(j.tick)
			return false
		}
	}, 5*time.Second, time.Millisecond)
}

func (j *Job[S]) Collect(reader *Reader[S], result ReadResult[S]) string {
	j.t.Helper()
	j.BeginCollection(reader)
	reader.Respond(result)
	var wire strings.Builder
	for {
		chunk := Receive(j.t, j.Output)
		wire.WriteString(chunk)
		if strings.Contains(chunk, "_data_collection_status'\nSET") {
			return wire.String()
		}
	}
}

func Receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for managed job")
		var zero T
		return zero
	}
}
