// SPDX-License-Identifier: GPL-3.0-or-later

package otlp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOTLPShutdownCountsMarshalFailureAsUnsent(t *testing.T) {
	server := startOTLPFixture(t, nil)
	writer, summaries, recorder := startShutdownTestWriter(t, server, "1h")

	entry := testTrapEntry()
	entry.Message = "invalid \xff UTF-8"
	require.NoError(t, writer.Write(entry))
	require.ErrorContains(t, writer.Close(), "invalid UTF-8")

	require.Len(t, server.requests(), 1, "only the preflight RPC reached the server")
	require.Len(t, summaries, 1)
	require.Equal(t, ShutdownSummary{Unsent: 1}, <-summaries)
	require.Equal(t, uint64(1), recorder.failedEntries())
}

func TestOTLPShutdownCountsExportStartedDuringDrainAsUnconfirmed(t *testing.T) {
	server := startOTLPFixture(t, nil)
	writer, summaries, _ := startShutdownTestWriter(t, server, "1h")

	canceled := make(chan error, 1)
	server.setExportHandler(func(ctx context.Context) (*collogpb.ExportLogsServiceResponse, error) {
		<-ctx.Done()
		canceled <- ctx.Err()
		return nil, ctx.Err()
	})
	require.NoError(t, writer.Write(testTrapEntry()))
	writer.beginShutdown(time.Second)
	require.ErrorIs(t, writer.Close(), context.DeadlineExceeded)

	select {
	case err := <-canceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive and then cancel the shutdown export")
	}
	require.Len(t, server.requests(), 2, "preflight and one data RPC")
	require.Len(t, summaries, 1)
	require.Equal(t, ShutdownSummary{Unconfirmed: 1}, <-summaries)
}

func TestOTLPShutdownKeepsEarlierHandoffAcrossLocalRetryFailure(t *testing.T) {
	server := startOTLPFixture(t, nil)
	writer, summaries, recorder := startShutdownTestWriter(t, server, "10ms")

	received := make(chan struct{})
	notifyReceived := sync.OnceFunc(func() { close(received) })
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	server.setExportHandler(func(ctx context.Context) (*collogpb.ExportLogsServiceResponse, error) {
		notifyReceived()
		select {
		case <-release:
			return nil, status.Error(codes.Internal, "fixture failed after receiving the export")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	require.NoError(t, writer.Write(testTrapEntry()))
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("the first record did not reach the server")
	}

	// The retry contains both the possibly delivered prefix and a new record
	// that causes the entire retry to fail before reaching the transport.
	entry := testTrapEntry()
	entry.Message = "invalid \xff UTF-8"
	require.NoError(t, writer.Write(entry))
	writer.BeginShutdown()
	unblock()
	require.ErrorContains(t, writer.Close(), "invalid UTF-8")

	requests := server.requests()
	require.Len(t, requests, 2, "the only data RPC was the first attempt")
	resources := requests[1].GetResourceLogs()
	require.Len(t, resources, 1)
	scopes := resources[0].GetScopeLogs()
	require.Len(t, scopes, 1)
	require.Len(t, scopes[0].GetLogRecords(), 1)
	require.Len(t, summaries, 1)
	require.Equal(t, ShutdownSummary{Unsent: 1, Unconfirmed: 1}, <-summaries)
	require.Equal(t, uint64(2), recorder.failedEntries(), "count each record's failure once")
}

func startShutdownTestWriter(
	t *testing.T, server *otlpFixture, flushInterval string,
) (*Writer, <-chan ShutdownSummary, *outcomeRecorder) {
	t.Helper()
	policy, err := Normalize(Config{
		Endpoint: server.endpoint, RequestTimeout: "30s", FlushInterval: flushInterval, BatchSize: 2,
	})
	require.NoError(t, err)
	summaries := make(chan ShutdownSummary, 2)
	recorder := &outcomeRecorder{}
	writer, err := Prepare(t.Context(), "local", policy, Options{
		Authoritative:  true,
		Report:         recorder.report,
		ReportShutdown: func(summary ShutdownSummary) { summaries <- summary },
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	require.NoError(t, writer.Start())
	return writer, summaries, recorder
}
