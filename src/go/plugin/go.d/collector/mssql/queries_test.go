// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJobQueries(t *testing.T) {
	const enabledOnly = "AND j.enabled = 1"

	tests := map[string]struct {
		query           string
		wantEnabledOnly bool
	}{
		"last executions of enabled jobs":    {query: queryJobLastExecutions, wantEnabledOnly: true},
		"last executions of all jobs":        {query: queryJobLastExecutionsAll},
		"current executions of enabled jobs": {query: queryJobCurrentExecutions, wantEnabledOnly: true},
		"current executions of all jobs":     {query: queryJobCurrentExecutionsAll},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.wantEnabledOnly, strings.Contains(test.query, enabledOnly))
			// SQL Server 2008 has neither function.
			assert.NotContains(t, strings.ToUpper(test.query), "TRY_CONVERT")
			assert.NotContains(t, strings.ToUpper(test.query), "LEAD(")
		})
	}
}
