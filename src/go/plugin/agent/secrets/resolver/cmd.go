// SPDX-License-Identifier: GPL-3.0-or-later

package secretresolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

const defaultCommandTimeout = 10 * time.Second

func resolveCmd(ctx context.Context, cmdLine, original string, timeout time.Duration) (string, error) {
	parts := strings.Fields(cmdLine)
	if len(parts) == 0 {
		return "", fmt.Errorf("resolving secret '%s': empty command", original)
	}
	if !filepath.IsAbs(parts[0]) {
		return "", fmt.Errorf("resolving secret '%s': command path must be absolute, got '%s'", original, parts[0])
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := secretCommandContext(ctx, parts[0], parts[1:]...)
	out, err := runSecretCommand(cmd)
	if err != nil {
		if cmd.Process != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("resolving secret '%s': command timed out after %s", original, timeout)
		}
		return "", fmt.Errorf("resolving secret '%s': command failed: %w", original, err)
	}

	value := strings.TrimSpace(string(out))
	logResolved(ctx, "resolved secret via command '%s'", parts[0])
	return value, nil
}

// Keep secret output bounded and stderr out of errors, including failures in nd-run. Cancellation ends the command's
// whole process tree.
func runSecretCommand(cmd *exec.Cmd) ([]byte, error) {
	cmd.Stderr = io.Discard
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	wait, err := ndexec.StartCommand(cmd)
	if err != nil {
		return nil, err
	}
	out, readErr := readBoundedSecret(stdout, MaximumAtomicResolvedBytes)
	if readErr != nil {
		_ = cmd.Cancel()
	}
	waitErr := wait()
	if readErr != nil || waitErr != nil {
		return nil, errors.Join(readErr, waitErr)
	}
	return out, nil
}
