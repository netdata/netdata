// SPDX-License-Identifier: GPL-3.0-or-later

package ndexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
)

const stderrLimit = 8 << 10 // 8 KiB

// commandWaitDelay is how long waiting for a command keeps reading output that its descendants hold open after the
// command exits or is canceled.
const commandWaitDelay = 250 * time.Millisecond

// Runner holds helper paths for execution.
type runner struct {
	ndRunPath  string
	ndSudoPath string
}

func newRunnerFromBuildinfo() *runner {
	var sfx string
	if runtime.GOOS == "windows" {
		sfx = ".exe"
	}
	return &runner{
		ndRunPath:  filepath.Join(buildinfo.NetdataBinDir, "nd-run"+sfx),
		ndSudoPath: filepath.Join(buildinfo.PluginsDir, "ndsudo"+sfx),
	}
}

var defaultRunner = newRunnerFromBuildinfo()

// UnprivilegedCommandContext constructs an unstarted command through nd-run.
// The caller owns stdio and output limits. It does not log arguments or output.
// Start it with StartCommand, so that cancellation ends its whole process tree as in the Run helpers.
func UnprivilegedCommandContext(ctx context.Context, binPath string, args ...string) *exec.Cmd {
	argv := append([]string{binPath}, args...)
	return commandContext(ctx, defaultRunner.ndRunPath, argv...)
}

// UnprivilegedCommandContextWithPreservedEnv is UnprivilegedCommandContext with
// application environment preservation enabled. nd-run still resets USER,
// LOGNAME, HOME, SHELL and LC_ALL. An older or missing helper fails closed.
func UnprivilegedCommandContextWithPreservedEnv(ctx context.Context, binPath string, args ...string) *exec.Cmd {
	return commandContext(ctx, defaultRunner.ndRunPath, preservedEnvArgs(binPath, args)...)
}

func preservedEnvArgs(binPath string, args []string) []string {
	return append([]string{"--preserve-env", "--", binPath}, args...)
}

// StartCommand starts cmd, which must come from exec.CommandContext, so that canceling its context ends the command's
// whole process tree, not only the command: its process group on Unix, its Job Object on Windows. It sets cmd.Cancel,
// cmd.WaitDelay and process-creation attributes in cmd.SysProcAttr. Wait for the command with the returned function
// instead of cmd.Wait. Descendants of a command that exits on its own keep running; if they hold its output open, the
// wait stops reading it after a short delay and reports exec.ErrWaitDelay unless the command failed.
func StartCommand(cmd *exec.Cmd) (wait func() error, err error) {
	return startCommand(cmd)
}

// RunUnprivileged runs binPath via nd-run with a timeout.
// Returns stdout. On error, wraps the original error and includes a trimmed stderr snippet.
func RunUnprivileged(log *logger.Logger, timeout time.Duration, binPath string, args ...string) ([]byte, error) {
	out, _, err := RunUnprivilegedWithCmd(log, timeout, binPath, args...)
	return out, err
}

// RunNDSudo runs cmd via ndsudo with a timeout.
// Returns stdout. On error, wraps the original error and includes a trimmed stderr snippet.
// The timeout holds even for a root command the caller cannot signal; see RunNDSudoWithCmd.
func RunNDSudo(log *logger.Logger, timeout time.Duration, cmd string, args ...string) ([]byte, error) {
	out, _, err := RunNDSudoWithCmd(log, timeout, cmd, args...)
	return out, err
}

// RunUnprivilegedWithCmd runs binPath via nd-run and also returns the formatted command string.
func RunUnprivilegedWithCmd(log *logger.Logger, timeout time.Duration, binPath string, args ...string) ([]byte, string, error) {
	argv := append([]string{binPath}, args...)
	out, cmd, _, err := defaultRunner.run(log, timeout, "", defaultRunner.ndRunPath, "RunUnprivileged", nil, argv...)
	return out, cmd, err
}

// RunNDSudoWithCmd runs cmd via ndsudo and also returns the formatted command string.
//
// ndsudo runs the command as root, which an unprivileged caller cannot signal. At the timeout the command is
// terminated where permitted and its output is closed, so a command that keeps writing dies of SIGPIPE unless it
// handles SIGPIPE or EPIPE itself. If it has not exited a moment later, the call returns the timeout error anyway and
// the command is reaped when it ends. From the timeout until it exits, a call with the same command and arguments fails
// with ErrPreviousRunNotExited instead of starting another one. As with StartNDSudoProcess, a caller allowed to signal
// root processes also terminates descendants that outlive the command.
func RunNDSudoWithCmd(log *logger.Logger, timeout time.Duration, cmd string, args ...string) ([]byte, string, error) {
	return runNDSudo(log, timeout, append([]string{cmd}, args...))
}

// RunUnprivilegedWithEnv runs binPath via nd-run with a custom environment.
func RunUnprivilegedWithEnv(log *logger.Logger, timeout time.Duration, env []string, binPath string, args ...string) ([]byte, error) {
	out, _, err := RunUnprivilegedWithEnvCmd(log, timeout, env, binPath, args...)
	return out, err
}

// RunUnprivilegedWithEnvCmd runs binPath via nd-run with a custom environment and returns the formatted command string.
func RunUnprivilegedWithEnvCmd(log *logger.Logger, timeout time.Duration, env []string, binPath string, args ...string) ([]byte, string, error) {
	argv := append([]string{binPath}, args...)
	out, cmd, _, err := defaultRunner.run(log, timeout, "", defaultRunner.ndRunPath, "RunUnprivileged", env, argv...)
	return out, cmd, err
}

// RunOptions configure nd-run/ndsudo execution helpers.
type RunOptions struct {
	Env []string
	Dir string
}

// RunUnprivilegedWithOptions runs binPath via nd-run honoring the provided options.
func RunUnprivilegedWithOptions(log *logger.Logger, timeout time.Duration, opts RunOptions, binPath string, args ...string) ([]byte, error) {
	out, _, err := RunUnprivilegedWithOptionsCmd(log, timeout, opts, binPath, args...)
	return out, err
}

// RunUnprivilegedWithOptionsCmd is RunUnprivilegedWithOptions plus the formatted command string.
func RunUnprivilegedWithOptionsCmd(log *logger.Logger, timeout time.Duration, opts RunOptions, binPath string, args ...string) ([]byte, string, error) {
	argv := append([]string{binPath}, args...)
	out, cmd, _, err := defaultRunner.run(log, timeout, opts.Dir, defaultRunner.ndRunPath, "RunUnprivileged", opts.Env, argv...)
	return out, cmd, err
}

// RunUnprivilegedWithOptionsUsage runs binPath via nd-run and returns stdout, formatted command, resource usage and error.
func RunUnprivilegedWithOptionsUsage(log *logger.Logger, timeout time.Duration, opts RunOptions, binPath string, args ...string) ([]byte, string, ResourceUsage, error) {
	argv := append([]string{binPath}, args...)
	return defaultRunner.run(log, timeout, opts.Dir, defaultRunner.ndRunPath, "RunUnprivileged", opts.Env, argv...)
}

// RunUnprivilegedWithOptionsUsageContext runs binPath via nd-run using the caller
// context as the ownership boundary for cancellation and stop/reload propagation.
func RunUnprivilegedWithOptionsUsageContext(
	ctx context.Context,
	log *logger.Logger,
	timeout time.Duration,
	opts RunOptions,
	binPath string,
	args ...string,
) ([]byte, string, ResourceUsage, error) {
	argv := append([]string{binPath}, args...)
	return defaultRunner.runContext(ctx, log, timeout, opts.Dir, defaultRunner.ndRunPath, "RunUnprivileged", opts.Env, argv...)
}

// SetRunnerPathsForTests overrides the nd-run and ndsudo helper paths.
// It returns a function that restores the previous paths.
func SetRunnerPathsForTests(ndRunPath, ndSudoPath string) func() {
	previousNDRunPath := defaultRunner.ndRunPath
	previousNDSudoPath := defaultRunner.ndSudoPath
	if ndRunPath != "" {
		defaultRunner.ndRunPath = ndRunPath
	}
	if ndSudoPath != "" {
		defaultRunner.ndSudoPath = ndSudoPath
	}
	return func() {
		defaultRunner.ndRunPath = previousNDRunPath
		defaultRunner.ndSudoPath = previousNDSudoPath
	}
}

// RunDirect runs binPath directly with a timeout, without any wrapper (nd-run/ndsudo).
// Returns stdout. On error, includes the command string and a trimmed stderr snippet.
func RunDirect(log *logger.Logger, timeout time.Duration, binPath string, args ...string) ([]byte, error) {
	out, cmd, _, err := RunDirectWithOptionsUsageContext(context.Background(), log, timeout, RunOptions{}, binPath, args...)
	if err != nil {
		return out, fmt.Errorf("'%s' execution failed: %w", cmd, err)
	}
	return out, nil
}

// RunDirectWithOptionsUsageContext runs binPath directly using the caller context
// while honoring the provided environment and working-directory options.
func RunDirectWithOptionsUsageContext(
	ctx context.Context,
	log *logger.Logger,
	timeout time.Duration,
	opts RunOptions,
	binPath string,
	args ...string,
) ([]byte, string, ResourceUsage, error) {
	return defaultRunner.runContext(ctx, log, timeout, opts.Dir, binPath, "RunDirect", opts.Env, args...)
}

// FindBinary searches for a binary by trying names in PATH first,
// then checking defaultPaths on the filesystem.
// Returns the first found path, or an error if not found.
func FindBinary(names []string, defaultPaths []string) (string, error) {
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}

	for _, path := range defaultPaths {
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			return path, nil
		}
	}

	if len(names) == 0 {
		return "", fmt.Errorf("executable not found in default locations")
	}
	return "", fmt.Errorf("executable not found in PATH (%s) or default locations", strings.Join(names, ", "))
}

func (r *runner) run(log *logger.Logger, timeout time.Duration, dir string, helperPath, label string, env []string, argv ...string) ([]byte, string, ResourceUsage, error) {
	return r.runContext(context.Background(), log, timeout, dir, helperPath, label, env, argv...)
}

func (r *runner) runContext(
	ctx context.Context,
	log *logger.Logger,
	timeout time.Duration,
	dir string,
	helperPath, label string,
	env []string,
	argv ...string,
) ([]byte, string, ResourceUsage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	ex := commandContext(ctx, helperPath, argv...)
	if dir != "" {
		ex.Dir = dir
	}
	if len(env) > 0 {
		ex.Env = env
	}

	if log != nil {
		log.Debugf("executing: %v", ex)
	}

	var stderr bytes.Buffer
	ex.Stderr = &stderr

	cmdStr := ex.String()

	var stdout bytes.Buffer
	ex.Stdout = &stdout
	wait, err := StartCommand(ex)
	if err == nil {
		err = wait()
	}
	out := stdout.Bytes()
	usage := extractUsage(ex.ProcessState)
	if err != nil {
		if ctx.Err() != nil {
			err = contextError(ctx)
		}
		return out, cmdStr, usage, runError(label, cmdStr, err, stderr.Bytes())
	}

	return out, cmdStr, usage, nil
}

// contextError returns why ctx ended, so callers can tell the execution timeout from caller-owned cancellation.
func contextError(ctx context.Context) error {
	cause := context.Cause(ctx)
	if cause != nil && !errors.Is(cause, ctx.Err()) {
		return cause
	}
	return ctx.Err()
}

// runError describes a failed run: the label, the command, the cause and a trimmed stderr snippet.
func runError(label, cmdStr string, err error, stderr []byte) error {
	s := string(stderr)
	if len(s) > stderrLimit {
		s = s[:stderrLimit] + "… (truncated)"
	}
	return fmt.Errorf("%s: %s: %w (stderr: %s)", label, cmdStr, err, strings.TrimSpace(s))
}

func commandContext(ctx context.Context, binPath string, args ...string) *exec.Cmd {
	if ctx == nil {
		ctx = context.Background()
	}
	return exec.CommandContext(ctx, binPath, args...) // No shell; arguments are passed separately.
}
