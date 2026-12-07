// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin

package otelorchestrator_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWorkerLifetimeEOFWhileBlocked(t *testing.T) {
	manager := os.Getenv("NETDATA_OTEL_ORCHESTRATOR_BIN")
	if manager == "" {
		t.Skip("set NETDATA_OTEL_ORCHESTRATOR_BIN to the built otel-orchestrator.plugin")
	}
	worker, err := filepath.Abs(filepath.Join(filepath.Dir(manager), "netdata-otelcol"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("startup", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// The file provider can validate this graph, but the file_log receiver
		// cannot acquire its checkpoint database during Collector startup.
		lock, err := os.OpenFile(filepath.Join(dir, "receiver_filelog_"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		const config = `
extensions:
  file_storage:
    directory: %q
    timeout: %s
receivers:
  file_log:
    include: [%q]
    storage: file_storage
exporters:
  otlp_grpc:
    endpoint: localhost:4317
    tls:
      insecure: true
service:
  extensions: [file_storage]
  telemetry:
    metrics:
      level: none
  pipelines:
    logs:
      receivers: [file_log]
      exporters: [otlp_grpc]
`
		locked := writeWorkerYAML(t, fmt.Sprintf(config, dir, "0s", filepath.Join(dir, "input.log")))
		finite := writeWorkerYAML(t, fmt.Sprintf(config, dir, "100ms", filepath.Join(dir, "input.log")))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if output, err := exec.CommandContext(ctx, worker, "validate", "--config=file:"+locked).CombinedOutput(); err != nil {
			t.Fatalf("validate blocked startup fixture: %v\n%s", err, output)
		}
		if output, err := exec.CommandContext(ctx, worker, "--config=file:"+finite).CombinedOutput(); err == nil ||
			!bytes.Contains(output, []byte("storage client: timeout")) {
			t.Fatalf("verify fixture holds the checkpoint database lock: %v\n%s", err, output)
		}
		requireWorkerEOFExit(t, worker, "managed", locked, func(logPath string) {
			waitForBlockedWorker(t, func() bool {
				logs, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				return bytes.Contains(logs, []byte("Starting extensions"))
			})
		})
	})

	t.Run("validation", func(t *testing.T) {
		t.Parallel()
		fifo := filepath.Join(t.TempDir(), "include.yaml")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		config := writeWorkerYAML(t, fmt.Sprintf("receivers:\n  file_log: ${file:%s}\n", fifo))
		requireWorkerEOFExit(t, worker, "managed-validate", config, func(_ string) {
			// A nonblocking writer can open only after the native provider has
			// attempted to open its read end. Keep the writer open without data.
			waitForBlockedWorker(t, func() bool {
				writer, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
				if errors.Is(err, syscall.ENXIO) {
					return false
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = syscall.Close(writer) })
				return true
			})
		})
	})
}

func writeWorkerYAML(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForBlockedWorker(t *testing.T, blocked func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !blocked() {
		if time.Now().After(deadline) {
			t.Fatal("worker did not reach blocked operation")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func requireWorkerEOFExit(t *testing.T, worker, mode, config string, blocked func(logPath string)) {
	t.Helper()
	var stdout bytes.Buffer
	stderr, err := os.Create(filepath.Join(t.TempDir(), "worker.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, worker, mode, config)
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		cancel()
		<-exited
	}()
	blocked(stderr.Name())
	select {
	case <-exited:
		t.Fatalf("worker unexpectedly exited before lifetime EOF: %v", exitErr)
	default:
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		logs, err := os.ReadFile(stderr.Name())
		if err != nil {
			t.Fatal(err)
		}
		if exitErr == nil || stdout.Len() != 0 || !strings.Contains(string(logs), "Collector exceeded shutdown grace period") {
			t.Fatalf("expected shutdown timeout without readiness: %v, stdout %q\n%s", exitErr, &stdout, logs)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("worker survived its shutdown grace period after lifetime EOF")
	}
}
