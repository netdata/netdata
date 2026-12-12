// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
)

const files = 128

// TestFileWorkload runs in its own process so only the child's TGID is used
// to check attribution. It also runs standalone for comparisons with the shipped plugin.
func TestFileWorkload(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_FILE_WORKER") != "1" {
		t.Skip("started by TestKernelCoverage")
	}
	dir := t.TempDir()
	data := make([]byte, 64*1024)
	for i := 0; i < files; i++ {
		name := filepath.Join(dir, fmt.Sprintf("data-%d", i))
		require.NoError(t, os.WriteFile(name, data, 0600))
		buf, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Len(t, buf, len(data))
		for range 4 {
			_, err = os.Stat(name)
			require.NoError(t, err)
		}
		_, err = os.ReadFile(name + "-missing")
		require.ErrorIs(t, err, os.ErrNotExist)
		require.ErrorIs(t, unix.Close(-1), unix.EBADF)
	}
}

// TestNoKernelBTF uses the normal reader entry points on an unsupported guest.
func TestNoKernelBTF(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_NO_BTF") != "1" {
		t.Skip("requires a development VM without running-kernel BTF")
	}
	_, err := os.Stat("/sys/kernel/btf/vmlinux")
	require.ErrorIs(t, err, os.ErrNotExist, "this check requires a kernel without exported BTF")
	t.Run("cachestat", func(t *testing.T) {
		checkNoBTF(t, func() (cachestat.Reader, error) { return cachestat.Open(false) })
	})
	t.Run("dcstat", func(t *testing.T) {
		checkNoBTF(t, func() (dcstat.Reader, error) { return dcstat.Open(false) })
	})
	t.Run("fd", func(t *testing.T) {
		checkNoBTF(t, func() (fd.Reader, error) { return fd.Open(false) })
	})
	t.Run("socket", func(t *testing.T) { checkNoBTF(t, socket.Open) })
	t.Run("tcpoutcome", func(t *testing.T) { checkNoBTF(t, tcpoutcome.Open) })
	t.Run("tcpaccept", func(t *testing.T) { checkNoBTF(t, tcpaccept.Open) })
	t.Run("tcpretransmit", func(t *testing.T) { checkNoBTF(t, tcpretransmit.Open) })
}

func checkNoBTF[R interface{ Close() }](t *testing.T, open func() (R, error)) {
	t.Helper()
	r, err := open()
	if err == nil {
		r.Close()
		t.Fatal("reader attached without running-kernel BTF")
	}
	require.ErrorContains(t, err, "/sys/kernel/btf/vmlinux")
}

type counts map[string]uint64

func TestKernelCoverage(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_KERNEL_COVERAGE") != "1" {
		t.Skip("requires a privileged development VM and ext4 TMPDIR")
	}
	var fs unix.Statfs_t
	require.NoError(t, unix.Statfs(t.TempDir(), &fs))
	require.EqualValues(t, unix.EXT4_SUPER_MAGIC, fs.Type, "use ext4 for page-cache and buffer activity")

	for _, mode := range []string{"host", "pid"} {
		pids := mode == "pid"
		t.Run("cachestat/"+mode, func(t *testing.T) {
			r, err := cachestat.Open(pids)
			require.NoError(t, err)
			defer r.Close()
			exercise(t, r.Read, r, pids, func(s cachestat.Snapshot) counts {
				return counts{"access": s.MarkPageAccessed, "dirty_buffer": s.MarkBufferDirty,
					"add_page": s.AddToPageCacheLru, "dirty_page": s.AccountPageDirtied}
			}, counts{"access": 1, "dirty_buffer": 1, "add_page": files, "dirty_page": files}, nil)
		})
		t.Run("dcstat/"+mode, func(t *testing.T) {
			r, err := dcstat.Open(pids)
			require.NoError(t, err)
			defer r.Close()
			readLookups := func() (dcstat.LookupCounters, error) {
				s, err := r.Read()
				return s.LookupCounters, err
			}
			exercise(t, readLookups, r, pids, func(s dcstat.LookupCounters) counts {
				return counts{"reference": s.Reference, "slow": s.Slow, "miss": s.Miss}
			}, counts{"reference": files, "slow": files, "miss": files}, func(c counts, event pidring.Event) {
				switch event.Action {
				case dcstat.PIDReference:
					c["reference"]++
				case dcstat.PIDSlow:
					c["slow"]++
				case dcstat.PIDSlowMiss:
					c["slow"]++
					c["miss"]++
				}
			})
		})
		t.Run("fd/"+mode, func(t *testing.T) {
			r, err := fd.Open(pids)
			require.NoError(t, err)
			defer r.Close()
			readHost := func() (fd.Snapshot, error) { return stableFDHost(r) }
			exercise(t, readHost, r, pids, func(s fd.Snapshot) counts {
				require.LessOrEqual(t, s.OpenErrors, s.Open)
				require.LessOrEqual(t, s.CloseErrors, s.Close)
				return counts{"open_ok": s.Open - s.OpenErrors, "open_err": s.OpenErrors,
					"close_ok": s.Close - s.CloseErrors, "close_err": s.CloseErrors}
			}, counts{"open_ok": 2 * files, "open_err": files, "close_ok": 2 * files, "close_err": files}, func(c counts, event pidring.Event) {
				var call string
				switch event.Action {
				case fd.PIDOpen:
					call = "open"
				case fd.PIDClose:
					call = "close"
				default:
					return
				}
				if event.Error {
					c[call+"_err"]++
				} else {
					c[call+"_ok"]++
				}
			})
		})
	}
}

// The fd call and error totals live in different map keys. Require a quiet
// sample before subtracting them to obtain the number of successful calls.
func stableFDHost(r fd.Reader) (fd.Snapshot, error) {
	previous, err := r.Read()
	if err != nil {
		return fd.Snapshot{}, err
	}
	for range 32 {
		current, err := r.Read()
		if err != nil || current == previous {
			return current, err
		}
		previous = current
	}
	return fd.Snapshot{}, errors.New("fd host counters kept changing between reads; use a quiet guest")
}

type ringReader interface {
	RunPIDs(context.Context, func([]pidring.Event)) error
}

func exercise[S any](t *testing.T, readHost func() (S, error), pidSource any, pids bool, fields func(S) counts, minimum counts, countEvent func(counts, pidring.Event)) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestFileWorkload$")
	cmd.Env = append(os.Environ(), "NETDATA_EBPF_TEST_FILE_WORKER=1")
	before, err := readHost()
	require.NoError(t, err)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	after, err := readHost()
	require.NoError(t, err)
	start, host := fields(before), fields(after)
	for name := range minimum {
		require.GreaterOrEqual(t, host[name], start[name], "%s decreased", name)
		host[name] -= start[name]
	}
	checkCounts(t, "host delta", host, minimum, nil)
	if !pids {
		return
	}

	pid := uint32(cmd.Process.Pid)
	switch src := pidSource.(type) {
	case interface{ ReadPID(uint32) (S, error) }:
		s, err := src.ReadPID(pid)
		require.NoError(t, err)
		checkCounts(t, "worker TGID map", fields(s), minimum, host)
	case ringReader:
		require.NotNil(t, countEvent)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		got := counts{}
		err := src.RunPIDs(ctx, func(batch []pidring.Event) {
			for _, event := range batch {
				if event.TGID == pid {
					countEvent(got, event)
				}
			}
			for name, min := range minimum {
				if got[name] < min {
					return
				}
			}
			cancel()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			require.ErrorIs(t, err, context.Canceled)
		}
		checkCounts(t, "worker TGID ring", got, minimum, host)
	default:
		t.Fatal("PID-enabled reader provides neither a process map nor a ring")
	}
}

func checkCounts(t *testing.T, scope string, got, minimum, host counts) {
	t.Helper()
	t.Logf("%s: %v", scope, got)
	for name, min := range minimum {
		if got[name] < min {
			t.Errorf("%s %s = %d, want at least %d", scope, name, got[name], min)
		}
		if host != nil && got[name] > host[name] {
			t.Errorf("%s %s = %d exceeds host delta %d", scope, name, got[name], host[name])
		}
	}
}
