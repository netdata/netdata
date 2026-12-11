// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"go.opentelemetry.io/collector/otelcol"
	"golang.org/x/sys/unix"
)

const managedShutdownGrace = 5 * time.Second

func runManaged(settings otelcol.CollectorSettings, mode string, args []string) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return errors.New("managed mode requires one absolute configuration path")
	}
	configURI := "file:" + args[0]
	if mode == "managed-validate" {
		command := otelcol.NewCommand(settings)
		command.SilenceErrors = true
		command.SetArgs([]string{"validate", "--config=" + configURI})
		return withManagedLifetime(command.ExecuteContext, nil)
	}

	settings.ConfigProviderSettings.ResolverSettings.URIs = []string{configURI}
	settings.DisableGracefulShutdown = true
	collector, err := otelcol.NewCollector(settings)
	if err != nil {
		return err
	}

	// Reserve the inherited stdout for readiness, including when a native
	// configuration explicitly sends its own logs to stdout.
	ready, err := reserveStdout()
	if err != nil {
		return fmt.Errorf("reserve readiness stream: %w", err)
	}
	defer ready.Close()

	run := func(ctx context.Context) error {
		err := collector.Run(ctx)
		// Collector.Run can return nil after a component signals a fatal
		// error and the service completes an orderly shutdown.
		if err == nil && ctx.Err() == nil {
			return errors.New("Collector stopped without a shutdown request")
		}
		return err
	}
	reportReady := func() (bool, error) {
		if collector.GetState() != otelcol.StateRunning {
			return false, nil
		}
		if _, err := io.WriteString(ready, "READY\n"); err != nil {
			return false, fmt.Errorf("send readiness: %w", err)
		}
		return true, nil
	}
	return withManagedLifetime(run, reportReady)
}

func withManagedLifetime(run func(context.Context) error, reportReady func() (bool, error)) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		// The manager holds the write end of this pipe for its lifetime.
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()

	done := make(chan error, 1)
	go func() {
		done <- run(ctx)
	}()

	var readinessTicks <-chan time.Time
	if reportReady != nil {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		readinessTicks = ticker.C
	}
	for {
		select {
		case <-readinessTicks:
			if ctx.Err() != nil {
				continue
			}
			ready, err := reportReady()
			if err != nil {
				cancel()
				return errors.Join(err, waitManagedShutdown(done))
			}
			if ready {
				readinessTicks = nil
			}
		case <-ctx.Done():
			return waitManagedShutdown(done)
		case err := <-done:
			return err
		}
	}
}

func waitManagedShutdown(done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(managedShutdownGrace):
		// A Collector component or config provider may ignore cancellation.
		// Returning lets the worker process exit and release its resources.
		return errors.New("Collector exceeded shutdown grace period")
	}
}

func reserveStdout() (*os.File, error) {
	fd, err := unix.FcntlInt(os.Stdout.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	stream := os.NewFile(uintptr(fd), "readiness")
	if err := unix.Dup2(int(os.Stderr.Fd()), int(os.Stdout.Fd())); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}
