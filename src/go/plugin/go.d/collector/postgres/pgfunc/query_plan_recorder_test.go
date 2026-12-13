// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fingerprints are pinned in internal/explain: a recorder must route its text to the matching one.
func TestPlanRecorder_Fingerprint(t *testing.T) {
	type result struct {
		fingerprint string
		cut         bool
	}
	tests := map[string]struct {
		kind    recordedPlanKind
		fixture string
		want    result
	}{
		// The fixture holds explain.PgsmPlanTextLimit bytes: pg_stat_monitor cut it.
		"pg_stat_monitor cut text": {
			kind:    pgStatMonitorRecorder,
			fixture: "recorded_pgsm24_cut.txt",
			want:    result{fingerprint: "92376b11913f41ca", cut: true},
		},
		"pg_stat_monitor complete text": {
			kind:    pgStatMonitorRecorder,
			fixture: "recorded_pgsm24_index_only.txt",
			want:    result{fingerprint: "2ecc7f63c392b86b"},
		},
		"Aurora text of the same length": {
			kind:    auroraRecorder,
			fixture: "recorded_pgsm24_cut.txt",
			want:    result{fingerprint: "6fcefc1d43b6a4a5"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "query_plan", tc.fixture))
			require.NoError(t, err)
			var got result
			got.fingerprint, got.cut = planRecorder{kind: tc.kind}.fingerprint(string(data), int64(len(data)))
			assert.Equal(t, tc.want, got)
		})
	}
}
