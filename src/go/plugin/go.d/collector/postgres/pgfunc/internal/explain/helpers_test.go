// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readPlanFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "query_plan", name))
	require.NoError(t, err)
	return string(data)
}

func parsePlanFixture(t *testing.T, name string) *Plan {
	t.Helper()
	plan, err := ParseJSON([]byte(readPlanFixture(t, name)))
	require.NoError(t, err)
	return plan
}

// pgsmFingerprint returns the fingerprint of a complete recorded text plan as pg_stat_monitor's budget sees it.
func pgsmFingerprint(text string) string {
	return Fingerprint(ParseText(PgsmFingerprintText(text, false)))
}

func assertPlanTableRows(t *testing.T, want, got []Row) {
	t.Helper()
	for i := range got {
		got[i].identity = nodeIdentity{}
	}
	assert.Equal(t, want, got)
}
