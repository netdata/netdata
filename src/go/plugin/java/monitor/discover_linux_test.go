// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryWithdrawnByPipeClosure(t *testing.T) {
	proc, history := t.TempDir(), t.TempDir()
	boot := filepath.Join(proc, "sys/kernel/random")
	require.NoError(t, os.MkdirAll(boot, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(boot, "boot_id"), []byte("11111111-1111-1111-1111-111111111111\n"), 0600))
	marker := filepath.Join(history, "42-100")
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelOnEOF(bufio.NewReader(r), cancel)
	require.NoError(t, w.Close())
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("closed pipe did not withdraw discovery")
	}
	_, err = discover(ctx, proc, history)
	require.ErrorIs(t, err, context.Canceled)
	_, err = liveAttempts(ctx, proc, history, "boot")
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, marker, "withdrawn discovery must not retire markers")
}

func TestDiscoverNativeBoundary(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(content), 0644))
	}
	link := func(path, target string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755))
		require.NoError(t, os.Symlink(target, filepath.Join(root, path)))
	}
	write("uptime", "133.45 0.00\n")
	write("sys/kernel/random/boot_id", "11111111-1111-1111-1111-111111111111\n")
	write("42/stat", "42 (java) S "+strings.Repeat("0 ", 18)+"12345 0")
	write("42/status", "Uid: 1001 1001 1001 1001\nGid: 1002 1002 1002 1002\n")
	write("42/cmdline", "java\x00-jar\x00/private/orders.jar\x00--password=not-returned\x00")
	link("42/exe", "/usr/bin/java")
	for _, ns := range []string{"pid", "user", "net"} {
		write("self/ns/"+ns, "")
		link("42/ns/"+ns, filepath.Join(root, "self/ns", ns))
	}
	link("self/root", root)
	link("42/root", root)
	// Mount namespace alone is deliberately irrelevant (systemd PrivateTmp).
	write("self/ns/mnt", "")
	write("42/ns/mnt", "")
	history := t.TempDir()
	found, err := discover(t.Context(), root, history)
	require.NoError(t, err)
	require.Len(t, found.Processes, 1)
	p := found.Processes[0]
	require.True(t, p.Eligible)
	require.Equal(t, protocol.DiscoveryVersion, found.Version)
	require.False(t, p.PriorLoad)
	require.NoError(t, reserve(history, protocol.AttachRequest{PID: p.PID, StartTime: p.StartTime}))
	prior, err := discover(t.Context(), root, history)
	require.NoError(t, err)
	marked := p
	marked.PriorLoad = true
	require.Equal(t, []protocol.Process{marked}, prior.Processes)
	write("uptime", "133.44 0.00\n")
	young, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, young.Eligible)
	require.Equal(t, "Waiting for JVM startup", young.Reason)
	write("uptime", "133.45 0.00\n")
	write("42/cmdline", "java\x00-jar\x00orders.jar\x00"+strings.Repeat("x", maxCommand))
	long, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, long.Eligible)
	write("42/cmdline", "java\x00-jar\x00orders.jar\x00")
	require.Equal(t, "orders.jar", p.Application)
	require.Equal(t, "11111111-1111-1111-1111-111111111111-42:12345", p.Instance())
	for _, ns := range []string{"pid", "user", "net"} {
		require.NoError(t, os.Remove(filepath.Join(root, "42/ns", ns)))
		write("42/ns/"+ns, "")
		p, err := inspect(root, 42, p.BootID)
		require.NoError(t, err)
		require.False(t, p.Eligible)
		require.Contains(t, p.Reason, ns)
		require.NoError(t, os.Remove(filepath.Join(root, "42/ns", ns)))
		link("42/ns/"+ns, filepath.Join(root, "self/ns", ns))
	}
	require.NoError(t, os.Remove(filepath.Join(root, "42/root")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "different-root"), 0755))
	link("42/root", filepath.Join(root, "different-root"))
	different, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, different.Eligible)
	require.Contains(t, different.Reason, "root filesystem")
	require.NoError(t, os.Remove(filepath.Join(root, "42/root")))
	link("42/root", root)
	write("42/status", "Uid: 0 1001 0 1001\nGid: 1002 1002 1002 1002\n")
	mixed, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, mixed.Eligible)
	require.EqualValues(t, 1001, mixed.UID)
	require.Contains(t, mixed.Reason, "Mixed process credentials")
	write("42/status", "Uid: 0 0 0 0\nGid: 0 0 0 0\n")
	p2, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, p2.Eligible)
	require.Contains(t, p2.Reason, "Root-owned")
}

func TestDiscoveryResponseBudget(t *testing.T) {
	// All target-controlled display values use the ASCII identifier alphabet.
	// Include a long refusal reason and the maximum integer widths.
	p := protocol.Process{
		PID:         math.MaxInt,
		StartTime:   math.MaxUint64,
		BootID:      strings.Repeat("a", 36),
		UID:         math.MaxUint32,
		GID:         math.MaxUint32,
		Application: strings.Repeat("a", 128),
		Location:    "Unsupported namespace/root filesystem",
		Reason:      strings.Repeat("a", 64),
		PriorLoad:   true,
	}
	out := protocol.Discovery{Version: protocol.DiscoveryVersion}
	for range protocol.MaxProcesses {
		out.Processes = append(out.Processes, p)
	}
	body, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(body), protocol.MaxResponseSize)
}
