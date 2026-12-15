// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/tidwall/gjson"
)

type smartctlCli interface {
	scan(open bool) (*gjson.Result, error)
	probeSAT(deviceName, powerMode string) (*gjson.Result, error)
	deviceInfo(deviceName, deviceType, powerMode string) (*gjson.Result, error)
}

// ndsudoSmartctlCli executes smartctl via ndsudo (Linux)
type ndsudoSmartctlCli struct {
	*logger.Logger

	timeout time.Duration
}

func newNdsudoSmartctlCli(timeout time.Duration, log *logger.Logger) *ndsudoSmartctlCli {
	return &ndsudoSmartctlCli{
		Logger:  log,
		timeout: timeout,
	}
}

func (e *ndsudoSmartctlCli) scan(open bool) (*gjson.Result, error) {
	if open {
		return e.execute("smartctl-json-scan-open")
	}
	return e.execute("smartctl-json-scan")
}

func (e *ndsudoSmartctlCli) probeSAT(deviceName, powerMode string) (*gjson.Result, error) {
	return e.execute("smartctl-json-sat-probe", "--deviceName", deviceName, "--powerMode", powerMode)
}

func (e *ndsudoSmartctlCli) deviceInfo(deviceName, deviceType, powerMode string) (*gjson.Result, error) {
	return e.execute("smartctl-json-device-info",
		"--deviceName", deviceName,
		"--deviceType", deviceType,
		"--powerMode", powerMode,
	)
}

func (e *ndsudoSmartctlCli) execute(cmd string, args ...string) (*gjson.Result, error) {
	bs, cmdStr, err := ndexec.RunNDSudoWithCmd(e.Logger, e.timeout, cmd, args...)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isExecExitCode(err, 1) || len(bs) == 0 {
			return nil, fmt.Errorf("'%s' execution failed: %v", cmdStr, err)
		}
	}

	return parseOutput(cmdStr, bs, e.Logger)
}

// directSmartctlCli executes smartctl directly (Windows only)
type directSmartctlCli struct {
	*logger.Logger

	smartctlPath string
	timeout      time.Duration
}

func newDirectSmartctlCli(smartctlPath string, timeout time.Duration, log *logger.Logger) *directSmartctlCli {
	return &directSmartctlCli{
		Logger:       log,
		smartctlPath: smartctlPath,
		timeout:      timeout,
	}
}

func (e *directSmartctlCli) scan(open bool) (*gjson.Result, error) {
	args := []string{"--json", "--scan"}
	if open {
		args = append(args, "--scan-open")
	}
	return e.execute(args...)
}

func (e *directSmartctlCli) probeSAT(deviceName, powerMode string) (*gjson.Result, error) {
	return e.execute("--json", "--all", "--device", "sat", "--nocheck", powerMode, deviceName)
}

func (e *directSmartctlCli) deviceInfo(deviceName, deviceType, powerMode string) (*gjson.Result, error) {
	args := []string{
		"--json",
		"--xall",
		"--device", deviceType,
		"--nocheck", powerMode,
		deviceName,
	}
	return e.execute(args...)
}

func (e *directSmartctlCli) execute(args ...string) (*gjson.Result, error) {
	bs, cmdStr, _, err := ndexec.RunDirectWithOptionsUsageContext(context.Background(), e.Logger, e.timeout,
		ndexec.RunOptions{}, e.smartctlPath, args...)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isExecExitCode(err, 1) || len(bs) == 0 {
			return nil, fmt.Errorf("'%s' execution failed: %v", cmdStr, err)
		}
	}

	return parseOutput(cmdStr, bs, e.Logger)
}

// parseOutput parses smartctl JSON output. It returns the response together
// with an error when smartctl reports a fatal error, so callers can classify it.
func parseOutput(cmdStr string, bs []byte, log *logger.Logger) (*gjson.Result, error) {
	if len(bs) == 0 {
		return nil, fmt.Errorf("'%s' returned no output", cmdStr)
	}

	if logger.Level.Enabled(slog.LevelDebug) {
		var buf bytes.Buffer
		if err := json.Compact(&buf, bs); err == nil {
			log.Debugf("exec: %v, resp: %s", cmdStr, buf.String())
		}
	}

	if !gjson.ValidBytes(bs) {
		return nil, fmt.Errorf("'%s' returned invalid JSON output", cmdStr)
	}

	res := gjson.ParseBytes(bs)
	if !res.Get("smartctl.exit_status").Exists() {
		return nil, fmt.Errorf("'%s' returned unexpected data", cmdStr)
	}

	// smartctl also reports errors next to valid data. Only a fatal exit status with an error message
	// fails the command.
	if exitStatusHasAnyBit(&res, 0, 1) {
		for _, msg := range res.Get("smartctl.messages").Array() {
			if msg.Get("severity").String() == "error" {
				return &res, fmt.Errorf("'%s' reported an error: %s", cmdStr, msg.Get("string"))
			}
		}
	}

	return &res, nil
}

func isExecExitCode(err error, exitCode int) bool {
	var v *exec.ExitError
	return errors.As(err, &v) && v.ExitCode() == exitCode
}

// exitStatusHasAnyBit reports whether any of the given bits is set in the
// smartctl exit status. Bits 0-1 indicate fatal conditions (command line
// error, device open failure). Bits 2-7 indicate disk health conditions, but
// the output data is still valid.
// https://manpages.debian.org/bullseye/smartmontools/smartctl.8.en.html#EXIT_STATUS
func exitStatusHasAnyBit(r *gjson.Result, bit int, bits ...int) bool {
	status := int(r.Get("smartctl.exit_status").Int())

	for _, b := range append([]int{bit}, bits...) {
		if status&(1<<b) != 0 {
			return true
		}
	}

	return false
}

// isDeviceInLowPowerMode reports whether smartctl skipped the device because
// of --nocheck.
func isDeviceInLowPowerMode(r *gjson.Result) bool {
	return lowPowerMessage(r) != ""
}

// lowPowerMessage returns the smartctl message saying that it skipped a
// device in a low-power mode, or an empty string.
func lowPowerMessage(r *gjson.Result) string {
	if !exitStatusHasAnyBit(r, 1) {
		return ""
	}
	for _, msg := range r.Get("smartctl.messages").Array() {
		text := msg.Get("string").String()
		if strings.HasPrefix(text, "Device is in") && strings.Contains(text, "mode") {
			return text
		}
	}
	return ""
}

func isDeviceOpenFailedNoSuchDevice(r *gjson.Result) bool {
	if !exitStatusHasAnyBit(r, 1) {
		return false
	}

	return slices.ContainsFunc(r.Get("smartctl.messages").Array(), func(msg gjson.Result) bool {
		return strings.HasSuffix(msg.Get("string").String(), "No such device")
	})
}
