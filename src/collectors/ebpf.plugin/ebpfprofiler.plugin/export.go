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

	// droppedSampleAttributes are near-unique per sample and of little use as
	// filters. The receiver indexes every attribute, so they are left out.
	attrThreadID  = "thread.id"
	attrCPUNumber = "cpu.logical_number"
	// attrFileID names an executable on a mapping; the symbolizer's key.
	attrFileID = "process.executable.build_id.htlhash"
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
func (e *exporter) consumer(sym *symbolizer) xconsumer.Profiles {
	next, _ := xconsumer.NewProfiles(func(ctx context.Context, profiles pprofile.Profiles) error {
		rewrite(profiles, sym)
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

// rewrite prepares a batch for export: it names the native frames the engine
// left without a function, and removes the sample attributes that would only
// add index entries.
func rewrite(profiles pprofile.Profiles, sym *symbolizer) {
	dict := profiles.Dictionary()
	strings := dict.StringTable()
	str := func(i int32) string {
		if i < 0 || int(i) >= strings.Len() {
			return ""
		}
		return strings.At(int(i))
	}

	attrs := dict.AttributeTable()
	dropped := make(map[int32]bool)
	fileIDs := make(map[int32]string) // attribute index -> file ID
	for i := 0; i < attrs.Len(); i++ {
		switch str(attrs.At(i).KeyStrindex()) {
		case attrThreadID, attrCPUNumber:
			dropped[int32(i)] = true
		case attrFileID:
			fileIDs[int32(i)] = attrs.At(i).Value().Str()
		}
	}

	nameFrames(dict, sym, fileIDs)

	if len(dropped) == 0 {
		return
	}
	resources := profiles.ResourceProfiles()
	for r := 0; r < resources.Len(); r++ {
		scopes := resources.At(r).ScopeProfiles()
		for s := 0; s < scopes.Len(); s++ {
			profs := scopes.At(s).Profiles()
			for p := 0; p < profs.Len(); p++ {
				samples := profs.At(p).Samples()
				for i := 0; i < samples.Len(); i++ {
					indices := samples.At(i).AttributeIndices()
					kept := make([]int32, 0, indices.Len())
					for _, index := range indices.AsRaw() {
						if !dropped[index] {
							kept = append(kept, index)
						}
					}
					indices.FromRaw(kept)
				}
			}
		}
	}
}

// nameFrames gives every location without a line the function its address
// belongs to, when the symbolizer knows the location's executable. The engine
// already moved return addresses back into their call instruction.
func nameFrames(dict pprofile.ProfilesDictionary, sym *symbolizer, fileIDs map[int32]string) {
	mappings := dict.MappingTable()
	mappingFile := make([]string, mappings.Len())
	for m := 0; m < mappings.Len(); m++ {
		for _, index := range mappings.At(m).AttributeIndices().AsRaw() {
			if id, ok := fileIDs[index]; ok {
				mappingFile[m] = id
			}
		}
	}

	strings := dict.StringTable()
	functions := dict.FunctionTable()
	named := make(map[string]int32) // function name -> function index
	locations := dict.LocationTable()
	for l := 0; l < locations.Len(); l++ {
		loc := locations.At(l)
		mapping := int(loc.MappingIndex())
		if loc.Lines().Len() > 0 || mapping <= 0 || mapping >= len(mappingFile) || mappingFile[mapping] == "" {
			continue
		}
		name, ok := sym.lookup(mappingFile[mapping], loc.Address())
		if !ok {
			continue
		}
		function, seen := named[name]
		if !seen {
			strings.Append(name)
			fn := functions.AppendEmpty()
			fn.SetNameStrindex(int32(strings.Len() - 1))
			function = int32(functions.Len() - 1)
			named[name] = function
		}
		loc.Lines().AppendEmpty().SetFunctionIndex(function)
	}
}
