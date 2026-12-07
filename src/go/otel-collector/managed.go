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

func runManaged(settings otelcol.CollectorSettings, args []string) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return errors.New("managed mode requires one absolute configuration path")
	}
	settings.ConfigProviderSettings.ResolverSettings.URIs = []string{"file:" + args[0]}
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

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		// The manager holds the write end of this pipe for its lifetime.
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()

	done := make(chan error, 1)
	go func() {
		done <- collector.Run(ctx)
	}()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if ctx.Err() == nil && collector.GetState() == otelcol.StateRunning {
				ticker.Stop()
				if _, err := io.WriteString(ready, "READY\n"); err != nil {
					cancel()
					return errors.Join(fmt.Errorf("send readiness: %w", err), <-done)
				}
			}
		case err := <-done:
			// Collector.Run can return nil after a component signals a fatal
			// error and the service completes an orderly shutdown.
			if err == nil && ctx.Err() == nil {
				return errors.New("Collector stopped without a shutdown request")
			}
			return err
		}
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
