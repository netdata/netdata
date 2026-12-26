// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMSSQLMethods(t *testing.T) {
	methods := Methods()

	ids := make([]string, 0, len(methods))
	for _, method := range methods {
		ids = append(ids, method.ID)
	}
	assert.Equal(t, []string{
		"top-queries",
		"query-history",
		"query-plan",
		"plan-history",
		"running-queries",
		"deadlock-info",
		"error-info",
	}, ids)

	// The sort options must be known before any job runs.
	for _, method := range []funcapi.FunctionConfig{methods[0], methods[1], methods[3]} {
		require.NotEmpty(t, method.RequiredParams, method.ID)
		assert.Equal(t, paramSort, method.RequiredParams[0].ID, method.ID)
		assert.NotEmpty(t, method.RequiredParams[0].Options, method.ID)
	}
}
