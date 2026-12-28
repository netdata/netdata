// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/streamexec"
)

// loopModeSupported is false on Windows, where go.d.plugin can exit without stopping nvidia-smi and leave it running
// forever.
const loopModeSupported = runtime.GOOS != "windows"

// loopExec keeps nvidia-smi running in loop mode and returns its latest sample while that sample is fresh.
type loopExec struct {
	source       *streamexec.Source[[]byte]
	startTimeout time.Duration
	stopSource   func()
}

func newLoopExec(path string, cfg Config, log *logger.Logger) (*loopExec, error) {
	timeout := cfg.Timeout.Duration()
	interval, freshFor := loopTiming(cfg.UpdateEvery, timeout)

	source, err := streamexec.New(streamexec.Config[[]byte]{
		Name: "nvidia-smi",
		Start: func(ctx context.Context, stdout *os.File) (*ndexec.Process, error) {
			log.Debugf("executing '%s -q -x -l %d'", path, interval)
			opts := ndexec.ProcessOptions{
				Stdout: stdout,
			}
			return ndexec.StartUnprivilegedProcess(ctx, opts, path, "-q", "-x", "-l", strconv.Itoa(interval))
		},
		NewDecoder: func() streamexec.Decoder[[]byte] { return &sampleDecoder{} },
		Timing: streamexec.Timing{
			MaxSampleAge:    freshFor,
			StallTimeout:    freshFor,
			RestartDelayMin: time.Second,
			RestartDelayMax: 30 * time.Second,
		},
		Logger: log,
	})
	if err != nil {
		return nil, err
	}

	return &loopExec{
		source:       source,
		startTimeout: timeout,
	}, nil
}

// loopTiming returns the interval nvidia-smi samples at, in seconds, and how long a sample stays fresh. The interval is
// the data collection interval, capped at 5 seconds. Reading the GPUs can take up to timeout, so the next sample can
// arrive that much later than the interval.
func loopTiming(updateEvery int, timeout time.Duration) (interval int, freshFor time.Duration) {
	interval = min(updateEvery, 5)
	return interval, time.Duration(interval)*time.Second + timeout
}

// start runs nvidia-smi and waits for its first sample, at most for the configured timeout.
func (e *loopExec) start(ctx context.Context) error {
	if e.stopSource != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, e.startTimeout)
	defer cancel()

	stop, err := e.source.Background(ctx)
	if err != nil {
		return err
	}
	e.stopSource = stop

	return nil
}

func (e *loopExec) query(context.Context) ([]byte, error) {
	sample, ok := e.source.Latest()
	if !ok {
		return nil, errors.New("no fresh nvidia-smi sample")
	}
	return sample, nil
}

func (e *loopExec) stop() {
	if e.stopSource != nil {
		e.stopSource()
		e.stopSource = nil
	}
}

// sampleDecoder assembles each <nvidia_smi_log> document of the loop output into one sample and skips the lines
// between documents.
type sampleDecoder struct {
	buf    bytes.Buffer
	inside bool
}

func (d *sampleDecoder) Decode(line []byte) ([]byte, bool) {
	switch {
	case string(line) == "<nvidia_smi_log>":
		d.inside = true
		d.buf.Reset()
	case !d.inside:
		return nil, false
	}

	d.buf.Write(line)
	if string(line) != "</nvidia_smi_log>" {
		d.buf.WriteByte('\n')
		return nil, false
	}

	d.inside = false
	return bytes.Clone(d.buf.Bytes()), true
}
