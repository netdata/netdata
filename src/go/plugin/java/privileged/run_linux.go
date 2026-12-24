// SPDX-License-Identifier: GPL-3.0-or-later

package privileged

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"golang.org/x/sys/unix"
)

const helperDeadline = 25 * time.Second

// Run exposes only fixed operations. The worker entry has no elevated privileges.
func Run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected discover or attach")
	}
	if args[0] == "worker" {
		return runWorker(input)
	}
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return errors.New("nd-java-monitor requires ndsudo root execution")
	}
	policy, err := consent.Read()
	if err != nil || !policy.Enabled {
		return errors.New("Java activation disabled")
	}
	switch args[0] {
	case "discover":
		if _, err := os.Lstat(attemptsDir); !os.IsNotExist(err) && trusted(attemptsDir) != nil {
			return errors.New("cannot verify Java load history")
		}
		found, err := discover(procRoot, attemptsDir)
		if err != nil {
			return errors.New("cannot discover Java processes")
		}
		return json.NewEncoder(output).Encode(found)
	case "attach":
		var req protocol.AttachRequest
		reader := bufio.NewReaderSize(input, maxRequest)
		if err := decodeWithTimeout(reader, &req, 5*time.Second); err != nil {
			return errors.New("invalid attach request")
		}
		if err := validateRequest(req); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, helperDeadline)
		defer cancel()
		go cancelOnEOF(reader, cancel)
		r := attach(ctx, req)
		return json.NewEncoder(output).Encode(r)
	default:
		return errors.New("unsupported operation")
	}
}

func trusted(path string) error {
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return errors.New("bundled runtime is missing")
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode()&0022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("bundled runtime must be root-owned and not writable by other users")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

func bundle() string { return filepath.Join(buildinfo.StockDataDir, "java") }

func current(req protocol.AttachRequest) error {
	boot, err := bootID(procRoot)
	if err != nil || boot != req.BootID {
		return errors.New("Host boot identity changed")
	}
	p, err := inspect(procRoot, req.PID, boot)
	if err != nil || p == nil || !p.Eligible || p.StartTime != req.StartTime ||
		p.UID != req.UID || p.GID != req.GID || p.Application != req.Application {
		return errors.New("Process identity or eligibility changed")
	}
	return nil
}

func allowed(ctx context.Context, req protocol.AttachRequest) error {
	if err := current(req); err != nil {
		return err
	}
	if !headroom(procRoot, "/sys/fs/cgroup", req.PID) {
		return errors.New("Insufficient or unknown host or cgroup memory headroom")
	}
	policy, err := consent.Read()
	if err != nil || !policy.Allows(req.UID) {
		return errors.New("Activation policy no longer permits this load")
	}
	// Also check the pipe synchronously, including when the EOF watcher has
	// not yet been scheduled following a parent crash.
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	if n != 0 || err != nil || ctx.Err() != nil {
		return errors.New("Activation cancelled")
	}
	return nil
}

const (
	javaAgentJar       = "opentelemetry-javaagent.jar"
	javaAgentExtension = "netdata-javaagent-extension.jar"
	javaAgentConfig    = "opentelemetry-javaagent.properties"
)

func checkBundle() error {
	if !filepath.IsAbs(bundle()) {
		return errors.New("Missing Java bundle path")
	}
	for _, name := range []string{
		"runtime/bin/java", "attach/NetdataAttach.class", "VERSIONS",
		javaAgentJar, javaAgentExtension, javaAgentConfig,
	} {
		if err := trusted(filepath.Join(bundle(), name)); err != nil {
			return err
		}
	}
	versions, err := readBounded(filepath.Join(bundle(), "VERSIONS"), 1024)
	expected := fmt.Sprintf("Temurin JDK 21.0.12.1+1\nOpenTelemetry Java agent 2.34.0\nNetdata Java agent extension 1.0\nNetdata Java protocol %d\n", protocol.Version)
	if err != nil || string(versions) != expected {
		return errors.New("Incompatible Java monitoring bundle")
	}
	return nil
}

func attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	if err := allowed(ctx, req); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkBundle(); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkAttempt(req); err != nil {
		return result(protocol.Unknown, err.Error())
	}
	cmd := exec.Command("/proc/self/exe", "worker")
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	cmd.Dir = "/"
	credentials := &syscall.Credential{Uid: req.UID, Gid: req.GID, Groups: []uint32{}}
	input, err := cmd.StdinPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer output.Close()
	// The fork/exec thread passes no_new_privs to every worker thread and the JVM.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return result(protocol.Blocked, "Cannot inspect attachment capabilities")
	}
	capabilities[0].Inheritable, capabilities[1].Inheritable = 0, 0
	if unix.Capset(&header, &capabilities[0]) != nil || unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return result(protocol.Blocked, "Cannot restrict attachment privileges")
	}
	r := result(protocol.Blocked, "Worker failed before attachment")
	err = supervise(ctx, cmd, credentials, func() {
		defer input.Close()
		if json.NewEncoder(input).Encode(req) != nil {
			return
		}
		r = exchange(input, output, func(load bool) error {
			if err := checkBundle(); err != nil {
				return err
			}
			if load {
				if err := recordAttempt(req); err != nil {
					return err
				}
			}
			return allowed(ctx, req)
		})
	})
	if err != nil && r.Status == protocol.Attached {
		return result(protocol.Unknown, "Acknowledgement interrupted after load")
	}
	return r
}
