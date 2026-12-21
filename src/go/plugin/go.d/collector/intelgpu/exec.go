// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/streamexec"
)

type gpuTop interface {
	// start runs intel_gpu_top and waits for its first sample. It fails when intel_gpu_top exits first, completes no
	// sample within the stall timeout, or ctx ends.
	start(ctx context.Context) error
	// latestSample returns the newest sample as JSON, or an error when there is none or it is too old.
	latestSample() ([]byte, error)
	// stop ends intel_gpu_top. It can be called more than once.
	stop()
}

// gpuTopProcess keeps intel_gpu_top running through ndsudo.
type gpuTopProcess struct {
	source     *streamexec.Source[[]byte]
	stopSource func() // nil when intel_gpu_top is not started
}

func newGPUTopProcess(cfg Config, log *logger.Logger) (*gpuTopProcess, error) {
	interval := samplingInterval(cfg.UpdateEvery)
	command, args := "igt-json", []string{"--interval", strconv.FormatInt(interval.Milliseconds(), 10)}
	if cfg.Device != "" {
		command, args = "igt-device-json", append(args, "--device", cfg.Device)
	}

	source, err := streamexec.New(streamexec.Config[[]byte]{
		Name: "intel_gpu_top",
		Start: func(ctx context.Context, stdout *os.File) (*ndexec.Process, error) {
			log.Debugf("executing 'ndsudo %s %s'", command, strings.Join(args, " "))
			return ndexec.StartNDSudoProcess(ctx, ndexec.ProcessOptions{
				Stdout: stdout,
			}, command, args...)
		},
		NewDecoder: func() streamexec.Decoder[[]byte] { return &sampleDecoder{} },
		Timing:     sampleTiming(interval),
		Logger:     log,
	})
	if err != nil {
		return nil, err
	}

	return &gpuTopProcess{
		source: source,
	}, nil
}

func (p *gpuTopProcess) start(ctx context.Context) error {
	if p.stopSource != nil {
		return nil
	}
	stop, err := p.source.Background(ctx)
	if err != nil {
		return err
	}
	p.stopSource = stop
	return nil
}

func (p *gpuTopProcess) latestSample() ([]byte, error) {
	if sample, ok := p.source.Latest(); ok {
		return sample, nil
	}
	return nil, errors.New("no fresh intel_gpu_top sample")
}

func (p *gpuTopProcess) stop() {
	if p.stopSource != nil {
		p.stopSource()
		p.stopSource = nil
	}
}

// samplingInterval returns the intel_gpu_top sampling interval: half a second below the data collection interval, so
// every collection finds a new sample, or 0.9 seconds when collecting every second. It is capped at 2.5 seconds, so
// the stall timeout, which also bounds Cleanup's wait for intel_gpu_top, stays within the job manager's shutdown
// budget.
func samplingInterval(updateEvery int) time.Duration {
	if seconds := min(updateEvery, 3); seconds > 1 {
		return time.Duration(seconds)*time.Second - 500*time.Millisecond
	}
	return 900 * time.Millisecond
}

// sampleTiming keeps a sample current for two sampling intervals and replaces intel_gpu_top after three intervals and
// one second without a sample. The first sample takes two intervals: the decoder skips one, and intel_gpu_top completes
// a sample only when it starts the next one. The extra second leaves time for intel_gpu_top to start. The stall timeout
// also bounds Check's wait for the first sample and Cleanup's wait for intel_gpu_top, which go.d.plugin cannot signal,
// to exit.
func sampleTiming(interval time.Duration) streamexec.Timing {
	return streamexec.Timing{
		MaxSampleAge:    2 * interval,
		StallTimeout:    3*interval + time.Second,
		RestartDelayMin: time.Second,
		RestartDelayMax: 30 * time.Second,
	}
}
