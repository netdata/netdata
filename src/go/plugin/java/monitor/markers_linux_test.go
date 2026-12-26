// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestReserveLoad(t *testing.T) {
	refused := errors.New("refused")
	for name, test := range map[string]struct {
		marked     bool
		admission  error
		wantErr    string
		wantMarker bool
	}{
		"admitted":       {wantMarker: true},
		"refused":        {admission: refused, wantErr: "refused"},
		"already marked": {marked: true, wantErr: "Unable to reserve this JVM for loading", wantMarker: true},
	} {
		t.Run(name, func(t *testing.T) {
			markers := t.TempDir()
			marker := filepath.Join(markers, "42-1")
			if test.marked {
				require.NoError(t, createMarker(markers, 42, 1))
			}
			checked := false
			err := reserveLoad(markers, 42, 1, func() error {
				checked = true
				require.FileExists(t, marker, "the marker must precede the final check")
				return test.admission
			})
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.wantErr)
			}
			require.Equal(t, !test.marked, checked)
			if test.wantMarker {
				require.FileExists(t, marker)
			} else {
				require.NoFileExists(t, marker, "a JVM that was never loaded must not look loaded")
			}
		})
	}
}

func TestLiveMarkers(t *testing.T) {
	live := map[int]protocol.Process{42: {PID: 42, StartTime: 1, BootID: testBootID, PriorLoad: true}}
	tests := map[string]struct {
		stat string
		want map[int]protocol.Process
	}{
		"same process":     {stat: procStat("S", "1"), want: live},
		"unreadable entry": {stat: "broken", want: live},
		"reused PID":       {stat: procStat("S", "2"), want: map[int]protocol.Process{}},
		"zombie":           {stat: procStat("Z", "1"), want: map[int]protocol.Process{}},
		"no such process":  {want: map[int]protocol.Process{}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p, markers := fakeProcfs{t: t, root: t.TempDir()}, t.TempDir()
			require.NoError(t, createMarker(markers, 42, 1))
			require.Error(t, createMarker(markers, 42, 1), "a marker must not be created twice")
			if test.stat != "" {
				p.write("42/stat", test.stat)
			}
			got, err := liveMarkers(t.Context(), p.root, markers, testBootID)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
			if len(test.want) > 0 {
				require.Error(t, createMarker(markers, 42, 1), "the marker of a live process must remain")
			} else {
				require.NoError(t, createMarker(markers, 42, 1), "the marker of an exited process must be removed")
			}
		})
	}
}

func TestLiveMarkersAmbiguous(t *testing.T) {
	p, markers := fakeProcfs{t: t, root: t.TempDir()}, t.TempDir()
	p.write("42/stat", "broken")
	require.NoError(t, createMarker(markers, 42, 1))
	require.NoError(t, createMarker(markers, 42, 2))
	_, err := liveMarkers(t.Context(), p.root, markers, testBootID)
	require.EqualError(t, err, "ambiguous or oversized Java load history")
}

func TestLiveMarkersKeepsOtherFiles(t *testing.T) {
	markers := t.TempDir()
	names := []string{"+42-1", "0-1", "042-1", "42", "42-", "42-0", "42-01", "42-1-1", "42-x", "x-1"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(markers, name), nil, 0600))
	}
	got, err := liveMarkers(t.Context(), t.TempDir(), markers, testBootID)
	require.NoError(t, err)
	require.Empty(t, got)
	for _, name := range names {
		require.FileExists(t, filepath.Join(markers, name))
	}
}
