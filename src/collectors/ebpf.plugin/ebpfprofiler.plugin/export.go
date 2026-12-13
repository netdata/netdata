// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"context"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
)

const (
	exportTimeout = 10 * time.Second
	// failuresLogged bounds the export error lines: the first failures of a
	// run of them, then one line when exports work again.
	failuresLogged = 3
)

// exporter sends each batch of profiles to the OTLP/gRPC endpoint. A batch
// that cannot be sent is dropped: profiles are samples, and the next batch
// follows in seconds.
type exporter struct {
	conn     *grpc.ClientConn
	client   pprofileotlp.GRPCClient
	failures atomic.Int64 // consecutive failed exports
}

func newExporter(endpoint string) (*exporter, error) {
	// The endpoint is the Agent's own otel.plugin on the loopback interface.
	conn, err := grpc.NewClient(endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.UseCompressor(gzip.Name)))
	if err != nil {
		return nil, err
	}
	return &exporter{conn: conn, client: pprofileotlp.NewGRPCClient(conn)}, nil
}

func (e *exporter) close() { _ = e.conn.Close() }

// consumer is what the engine hands its profiles to.
func (e *exporter) consumer(sym *symbolizer, labels *workloadLabels) xconsumer.Profiles {
	rw := newRewriter(sym)
	rw.workload = labels.labels
	next, _ := xconsumer.NewProfiles(func(ctx context.Context, profiles pprofile.Profiles) error {
		labels.endReport()
		rw.rewrite(profiles)
		e.export(ctx, profiles)
		return nil
	}, consumer.WithCapabilities(consumer.Capabilities{MutatesData: true}))
	return next
}

func (e *exporter) export(ctx context.Context, profiles pprofile.Profiles) {
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	_, err := e.client.Export(ctx, pprofileotlp.NewExportRequestFromProfiles(profiles))
	if err != nil {
		if n := e.failures.Add(1); n <= failuresLogged {
			logf("export failed: %v", err)
		}
		return
	}
	if e.failures.Swap(0) > 0 {
		logf("export works again")
	}
}
