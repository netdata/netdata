// SPDX-License-Identifier: GPL-3.0-or-later

package otlp

import (
	"context"
	"sync/atomic"
	"time"

	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
)

type exportHandoffKey struct{}

type exportStatsHandler struct{}

func (exportStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (exportStatsHandler) HandleRPC(ctx context.Context, event stats.RPCStats) {
	if _, ok := event.(*stats.OutPayload); !ok {
		return
	}
	// gRPC emits OutPayload after handing the encoded request to the
	// transport. Delivery remains uncertain until a response arrives.
	if handedOff, ok := ctx.Value(exportHandoffKey{}).(*atomic.Bool); ok {
		handedOff.Store(true)
	}
}

func (exportStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (exportStatsHandler) HandleConn(context.Context, stats.ConnStats) {}

func (w *Writer) exportBatch(ctx context.Context, batch *pendingBatch, req *collogpb.ExportLogsServiceRequest) (uint64, error) {
	var handedOff atomic.Bool
	ctx = context.WithValue(ctx, exportHandoffKey{}, &handedOff)
	defer func() {
		// Record the handed-off prefix before worker panic recovery runs.
		// A later pre-send failure preserves the prefix from earlier attempts.
		if handedOff.Load() {
			batch.unconfirmed = uint64(len(batch.entries))
		}
	}()
	return otlpExport(ctx, w.client, w.headers, w.requestTimeout, req, w.reportDiagnostic)
}

func otlpExport(
	ctx context.Context,
	client collogpb.LogsServiceClient,
	headers metadata.MD,
	timeout time.Duration,
	req *collogpb.ExportLogsServiceRequest,
	reportDiagnostic func(uint64),
) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if len(headers) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, headers.Copy())
	}

	resp, err := client.Export(ctx, req)
	if err != nil {
		return 0, err
	}
	// Partial success acknowledges the request even when some records were
	// rejected. Retrying it can duplicate records the server already accepted.
	partial := resp.GetPartialSuccess()
	rejected := uint64(max(0, partial.GetRejectedLogRecords()))
	// Report the diagnostic without copying server-supplied text, which may contain sensitive values.
	if reportDiagnostic != nil && partial.GetErrorMessage() != "" {
		reportDiagnostic(rejected)
	}
	return rejected, nil
}
