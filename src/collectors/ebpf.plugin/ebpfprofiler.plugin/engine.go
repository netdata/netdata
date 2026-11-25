// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/receiver"
	"go.uber.org/zap"

	"go.opentelemetry.io/ebpf-profiler/collector"
	"go.opentelemetry.io/ebpf-profiler/collector/config"
	"go.opentelemetry.io/ebpf-profiler/probes/offcpu"
	"go.opentelemetry.io/ebpf-profiler/reporter"
)

// engine is a running OpenTelemetry eBPF profiler, embedded through its public
// OpenTelemetry Collector receiver API. It hands one batch of profiles per
// reporting interval to the consumer it was started with.
type engine struct {
	receiver component.Component
	offCPU   component.Component // nil when off-CPU profiling is off
}

func startEngine(cfg pluginConfig, executables reporter.ExecutableReporter, next xconsumer.Profiles) (*engine, error) {
	ctx := context.Background()
	telemetry := componenttest.NewNopTelemetrySettings()
	telemetry.Logger = zap.New(newEngineLog(engineLogLevels[cfg.Log.Level]))

	factory := collector.NewFactory()
	engineCfg := factory.CreateDefaultConfig().(*config.Config)
	engineCfg.SamplesPerSecond = cfg.CPU.SamplesPerSecond

	eng := &engine{}
	extensions := host{}
	if cfg.OffCPU.Enabled {
		// Off-CPU profiling is an extension the receiver looks up by ID from its host.
		offFactory := offcpu.NewFactory()
		offID := component.NewID(offFactory.Type())
		offCfg := offFactory.CreateDefaultConfig().(*offcpu.Config)
		offCfg.Threshold = cfg.OffCPU.Threshold
		offCPU, err := offFactory.Create(ctx, extension.Settings{ID: offID, TelemetrySettings: telemetry}, offCfg)
		if err != nil {
			return nil, fmt.Errorf("off-CPU probe: %w", err)
		}
		eng.offCPU = offCPU
		extensions[offID] = offCPU
		engineCfg.Probes = []component.ID{offID}
	}

	labels := newWorkloadLabels()
	create := collector.BuildProfilesReceiver(
		collector.WithExecutableReporter(executables),
		collector.WithProcessMetaEnricher(labels),
		// The default reporter, with the hook that puts the labels on samples.
		collector.WithReporterFactory(func(cfg *reporter.Config, next xconsumer.Profiles) (reporter.Reporter, error) {
			cfg.ExtraSampleAttrProd = labels
			return reporter.NewCollector(cfg, next)
		}))
	recv, err := create(ctx, receiver.Settings{ID: component.NewID(factory.Type()), TelemetrySettings: telemetry}, engineCfg, next)
	if err != nil {
		return nil, errors.Join(err, eng.shutdownOffCPU(ctx))
	}
	if err := recv.Start(ctx, extensions); err != nil {
		return nil, errors.Join(err, recv.Shutdown(ctx), eng.shutdownOffCPU(ctx))
	}
	eng.receiver = recv
	return eng, nil
}

func (e *engine) shutdown() {
	ctx := context.Background()
	if err := errors.Join(e.receiver.Shutdown(ctx), e.shutdownOffCPU(ctx)); err != nil {
		logf("profiler shutdown: %v", err)
	}
}

func (e *engine) shutdownOffCPU(ctx context.Context) error {
	if e.offCPU == nil {
		return nil
	}
	return e.offCPU.Shutdown(ctx)
}

// host exposes the extensions to the receiver.
type host map[component.ID]component.Component

func (h host) GetExtensions() map[component.ID]component.Component { return h }
