// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/filesystem"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFilesystemLatency(t *testing.T) {
	fs := os.Getenv("NETDATA_EBPF_TEST_FILESYSTEM")
	if fs == "" {
		t.Skip("requires a quiet, privileged disposable guest and a writable filesystem fixture")
	}
	magic := map[string]int64{"ext4": unix.EXT4_SUPER_MAGIC, "xfs": unix.XFS_SUPER_MAGIC,
		"btrfs": unix.BTRFS_SUPER_MAGIC, "nfs": unix.NFS_SUPER_MAGIC, "zfs": 0x2fc12fc1}
	require.Contains(t, magic, fs)
	root := os.Getenv("NETDATA_EBPF_TEST_FILESYSTEM_DIR")
	require.True(t, filepath.IsAbs(root), "supply an absolute path on a disposable filesystem")
	var stat unix.Statfs_t
	require.NoError(t, unix.Statfs(root, &stat))
	require.Equal(t, magic[fs], int64(stat.Type))

	missingBTF := os.Getenv("NETDATA_EBPF_TEST_FILESYSTEM_NO_MODULE_BTF") == "1"
	if missingBTF {
		_, err := os.Stat(filepath.Join("/sys/module", fs))
		require.NoError(t, err, "load the filesystem module before testing missing BTF")
		_, err = os.Stat(filepath.Join("/sys/kernel/btf", fs))
		require.ErrorIs(t, err, os.ErrNotExist, "use a module built without BTF")
	}

	reg := collectorapi.Registry{}
	filesystem.Register(reg)
	creator, _ := reg.Lookup("filesystem")
	c := creator.CreateV2().(*filesystem.Collector)
	c.Filesystems = []string{fs}
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := c.Run(ctx, func() {
		file, err := os.CreateTemp(root, "netdata-filesystem-")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.Remove(file.Name())) })
		require.NoError(t, file.Close())
		const workers, iterations = 4, 8
		ops := []string{"read", "write", "open", "sync"}
		if fs == "nfs" {
			ops[3] = "getattr"
		}
		counts := func() map[string]float64 {
			t.Helper()
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			counts := make(map[string]float64, len(ops))
			for _, op := range ops {
				point, ok := c.MetricStore().Read().Histogram(op+"_latency_microseconds", metrix.Labels{"filesystem": fs})
				if missingBTF {
					require.False(t, ok, "unavailable %s %s must have no histogram", fs, op)
					continue
				}
				require.True(t, ok, "missing %s %s heatmap", fs, op)
				counts[op] = point.Count
			}
			return counts
		}
		before := counts()
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				for range iterations {
					if err := filesystemCall(file.Name(), int64(i)*4096, fs == "nfs"); err != nil {
						errs <- err
						return
					}
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		after := counts()
		for op, count := range after {
			delta := count - before[op]
			t.Logf("%s %s completed methods %.0f", fs, op, delta)
			// NFSv4 can complete an open in lookup/create without entering its
			// file-open callback. The other operations must reach the driver.
			if fs == "nfs" && op == "open" {
				continue
			}
			require.GreaterOrEqual(t, delta, float64(workers*iterations))
		}
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
}

func filesystemCall(path string, offset int64, nfs bool) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	buf := make([]byte, 4096)
	if _, err := file.WriteAt(buf, offset); err != nil {
		return err
	}
	if _, err := file.ReadAt(buf, offset); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if nfs {
		var st unix.Statx_t
		if err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_STATX_FORCE_SYNC, unix.STATX_SIZE, &st); err != nil {
			return fmt.Errorf("statx: %w", err)
		}
	}
	return nil
}
