// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

// ebpf-profiler.plugin profiles every process of the host with the
// OpenTelemetry eBPF profiler and exports the profiles as OTLP to the local
// otel.plugin, which stores them and serves the otel-profiles Function.
// The plugin collects no metrics and serves no Function of its own.
package main

import (
	"context"
	"expvar"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

const pluginName = "ebpf-profiler.plugin"

func main() {
	out := &output{api: netdataapi.New(os.Stdout)}

	cfg, err := loadConfig(configPaths())
	if err != nil {
		disable(out, "%v", err)
	}
	if !cfg.Enabled {
		disable(out, "disabled in %s", configFile)
	}
	if err := checkKernel(); err != nil {
		disable(out, "%v", err)
	}
	if err := preflight("/proc", os.Geteuid()); err != nil {
		disable(out, "%v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	exp, err := newExporter(cfg.Endpoint)
	if err != nil {
		disable(out, "OTLP endpoint %q: %v", cfg.Endpoint, err)
	}
	defer exp.close()

	if cfg.Memory.LimitMiB > 0 {
		debug.SetMemoryLimit(int64(cfg.Memory.LimitMiB) << 20)
	}
	sym := newSymbolizer(cfg.Memory.SymbolsMiB << 20)
	if cfg.Debug.PprofAddress != "" {
		if err := startDebugListener(cfg.Debug.PprofAddress, sym); err != nil {
			logf("debug listener: %v", err)
		}
	}
	names := newAgentCgroupNames()
	defer names.close()
	expvar.Publish("cgroup_names", expvar.Func(names.stats))
	labels := newWorkloadLabels(names)
	eng, err := startEngine(cfg, sym, labels, exp.consumer(sym, labels))
	if err != nil {
		disable(out, "the eBPF profiler failed to start: %v", err)
	}
	defer eng.shutdown()
	logf("profiling at %d Hz, off-CPU %s, exporting to %s",
		cfg.CPU.SamplesPerSecond, onOff(cfg.OffCPU.Enabled), cfg.Endpoint)

	out.heartbeat(ctx)
}

// disable logs why the plugin cannot run and tells Netdata not to restart it.
func disable(out *output, format string, args ...any) {
	logf(format+"; disabling the plugin", args...)
	out.do(func(api *netdataapi.API) { api.DISABLE() })
	os.Exit(0)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// output serializes writes to stdout, which Netdata reads as the plugin protocol.
type output struct {
	mu  sync.Mutex
	api *netdataapi.API
}

func (o *output) do(fn func(api *netdataapi.API)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fn(o.api)
}

// heartbeat writes an empty line every second so Netdata knows the plugin is
// alive, until ctx ends or Netdata closes the pipe.
func (o *output) heartbeat(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			var err error
			o.do(func(api *netdataapi.API) { err = api.EMPTYLINE() })
			if err != nil {
				return
			}
		}
	}
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, pluginName+": "+format+"\n", args...)
}

// checkKernel rejects kernels older than 5.10, the minimum supported by the
// OpenTelemetry eBPF profiler.
func checkKernel() error {
	var uts syscall.Utsname
	if err := syscall.Uname(&uts); err != nil {
		return fmt.Errorf("uname: %w", err)
	}
	var release []byte
	for _, c := range uts.Release {
		if c == 0 {
			break
		}
		release = append(release, byte(c))
	}
	return checkKernelRelease(string(release))
}

func checkKernelRelease(release string) error {
	var major, minor int
	if _, err := fmt.Sscanf(release, "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot parse kernel release %q", release)
	}
	if major < 5 || (major == 5 && minor < 10) {
		return fmt.Errorf("kernel %s is older than 5.10", release)
	}
	return nil
}
