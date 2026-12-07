// SPDX-License-Identifier: GPL-3.0-or-later

package otelorchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func (c *Collector) Run(ctx context.Context, ready func()) error {
	childInput, lifetime, err := os.Pipe()
	if err != nil {
		return err
	}
	defer lifetime.Close()
	defer childInput.Close()
	status, childOutput, err := os.Pipe()
	if err != nil {
		return err
	}
	defer status.Close()
	defer childOutput.Close()

	// Closing lifetime lets the Collector flush on cancellation or loss of the manager.
	// The job retains an owned process handle to enforce a deadline on orderly teardown.
	p, err := ndexec.StartUnprivilegedProcess(context.WithoutCancel(ctx), ndexec.ProcessOptions{
		Stdin:  childInput,
		Stdout: childOutput,
	}, c.worker, "managed", c.path)
	if err != nil {
		return err
	}
	childInput.Close()
	childOutput.Close()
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
		case <-time.After(5 * time.Second):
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

func waitReady(ctx context.Context, status *os.File) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { status.Close() })
	defer stop()
	const ready = "READY\n"
	var buf [len(ready)]byte
	_, err := io.ReadFull(status, buf[:])
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || string(buf[:]) != ready {
		return errors.New("Collector failed to start its pipelines")
	}
	return nil
}
