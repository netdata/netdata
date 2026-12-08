// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

const (
	// validateTimeout bounds native validation of the selected pipeline file.
	validateTimeout = 15 * time.Second
	// startupTimeout bounds the wait for the worker to report running pipelines.
	startupTimeout = time.Minute
	// stopTimeout bounds orderly shutdown after the job closes the worker's
	// lifetime pipe. When the manager itself is lost, the worker applies its
	// own bound (managedShutdownGrace in src/go/otel-collector).
	stopTimeout = 5 * time.Second
)

func (c *Collector) startWorker(ctx context.Context, mode string, stdout *os.File) (*ndexec.Process, *os.File, error) {
	childInput, lifetime, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer childInput.Close()
	p, err := ndexec.StartUnprivilegedProcessWithPreservedEnv(ctx, ndexec.ProcessOptions{
		Stdin:  childInput,
		Stdout: stdout,
	}, c.worker, mode, c.path)
	if err != nil {
		lifetime.Close()
		return nil, nil, err
	}
	return p, lifetime, nil
}

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	status, childOutput, err := os.Pipe()
	if err != nil {
		return err
	}
	defer status.Close()

	// Closing lifetime lets the Collector flush on cancellation or loss of the manager.
	// The job retains an owned process handle to enforce a deadline on orderly teardown.
	p, lifetime, err := c.startWorker(context.WithoutCancel(ctx), "managed", childOutput)
	childOutput.Close()
	if err != nil {
		return err
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = p.Wait()
		close(done)
	}()
	defer func() {
		lifetime.Close()
		select {
		case <-done:
		case <-time.After(stopTimeout):
			_ = p.Close()
		}
	}()

	if err := waitReady(ctx, status); err != nil {
		return err
	}
	started := time.Now()
	c.started.Store(&started)
	defer c.started.Store(nil)
	ready()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		if waitErr != nil {
			return fmt.Errorf("Collector exited: %w", waitErr)
		}
		return errors.New("Collector exited unexpectedly")
	}
}

func waitReady(parent context.Context, status *os.File) error {
	ctx, cancel := context.WithTimeout(parent, startupTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { status.Close() })
	defer stop()
	const ready = "READY\n"
	var buf [len(ready)]byte
	_, err := io.ReadFull(status, buf[:])
	if ctxErr := ctx.Err(); ctxErr != nil {
		if parent.Err() == nil {
			return fmt.Errorf("Collector did not report running pipelines within %s: %w", startupTimeout, ctxErr)
		}
		return ctxErr
	}
	if err != nil || string(buf[:]) != ready {
		return errors.New("Collector failed to start its pipelines")
	}
	return nil
}
