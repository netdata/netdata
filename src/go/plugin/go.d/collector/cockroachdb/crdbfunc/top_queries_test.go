// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// The dashboard stacks the columns of a chart in one bar, so only a column that adds up to a total has a chart.
func TestTopQueries_ChartsOnlyTotals(t *testing.T) {
	for _, col := range topQueriesColumns {
		if col.Chart != nil {
			assert.Equal(t, funcapi.FieldSummarySum, col.Summary, col.Name)
		}
	}
}
