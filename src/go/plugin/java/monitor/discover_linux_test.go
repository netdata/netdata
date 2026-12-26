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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestDiscover(t *testing.T) {
	jvm, loadedJVM := fakeJVM(), fakeJVM()
	loadedJVM.PriorLoad = true
	require.Equal(t, testBootID+"-42:12345", jvm.Instance())

	tests := map[string]struct {
		prepare func(p fakeProcfs, markers string)
		want    []protocol.Process
	}{
		"no JVM": {
			prepare: func(p fakeProcfs, _ string) { p.remove("42") },
			want:    []protocol.Process{},
		},
		"no prior load": {
			prepare: func(fakeProcfs, string) {},
			want:    []protocol.Process{jvm},
		},
		"prior load": {
			prepare: func(_ fakeProcfs, markers string) { require.NoError(t, createMarker(markers, 42, 12345)) },
			want:    []protocol.Process{loadedJVM},
		},
		"prior load of an earlier process with this PID": {
			prepare: func(_ fakeProcfs, markers string) { require.NoError(t, createMarker(markers, 42, 12344)) },
			want:    []protocol.Process{jvm},
		},
		"prior load of a JVM that cannot be inspected": {
			prepare: func(p fakeProcfs, markers string) {
				p.write("7/stat", "broken")
				require.NoError(t, createMarker(markers, 7, 100))
			},
			want: []protocol.Process{{PID: 7, StartTime: 100, BootID: testBootID, PriorLoad: true}, jvm},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p, markers := newFakeProcfs(t), t.TempDir()
			test.prepare(p, markers)
			got, err := discover(t.Context(), p.root, markers)
			require.NoError(t, err)
			require.Equal(t, protocol.Discovery{Version: protocol.DiscoveryVersion, Processes: test.want}, got)
		})
	}
}

func TestDiscoverWithdrawn(t *testing.T) {
	p, markers := newFakeProcfs(t), t.TempDir()
	require.NoError(t, createMarker(markers, 42, 100))
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelOnWithdrawal(bufio.NewReader(r), cancel)
	require.NoError(t, w.Close())
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("closed pipe did not withdraw discovery")
	}
	_, err = discover(ctx, p.root, markers)
	require.ErrorIs(t, err, context.Canceled)
	_, err = liveMarkers(ctx, p.root, markers, testBootID)
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, filepath.Join(markers, "42-100"), "withdrawn discovery must not remove markers")
}

func TestDiscoveryResponseBudget(t *testing.T) {
	// All target-controlled display values use the ASCII identifier alphabet.
	// Include a long refusal reason and the maximum integer widths.
	p := protocol.Process{
		PID:         math.MaxInt,
		StartTime:   math.MaxUint64,
		BootID:      strings.Repeat("a", procfs.BootIDLength),
		UID:         math.MaxUint32,
		GID:         math.MaxUint32,
		Application: strings.Repeat("a", maxDisplayName),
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
