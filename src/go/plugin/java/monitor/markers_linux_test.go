// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAttemptLifetime(t *testing.T) {
	req := testRequest(t)
	for name, tt := range map[string]struct {
		stat   string
		retire bool
	}{
		"partial":  {"broken", false},
		"same":     {"42 (java) S " + strings.Repeat("0 ", 18) + "1 0", false},
		"replaced": {"42 (java) S " + strings.Repeat("0 ", 18) + "2 0", true},
		"zombie":   {"42 (java) Z " + strings.Repeat("0 ", 18) + "1 0", true},
		"gone":     {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			proc, dir := t.TempDir(), t.TempDir()
			require.NoError(t, createMarker(dir, req.PID, req.StartTime))
			require.Error(t, createMarker(dir, req.PID, req.StartTime))
			if tt.stat != "" {
				require.NoError(t, os.Mkdir(filepath.Join(proc, "42"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(proc, "42/stat"), []byte(tt.stat), 0600))
			}
			live, err := liveMarkers(t.Context(), proc, dir, req.BootID)
			require.NoError(t, err)
			require.Equal(t, !tt.retire, live[req.PID].PriorLoad)
			require.Equal(t, tt.retire, createMarker(dir, req.PID, req.StartTime) == nil)
		})
	}
}
