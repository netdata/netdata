// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatsViewReaderClassifyText_RefusalText(t *testing.T) {
	tests := map[string]struct {
		text        string
		previewOnly bool
		want        string
	}{
		"explainable read":      {text: "SELECT 1", want: ""},
		"unreadable text":       {text: "SELECT 'unterminated", want: reasonUnreadable},
		"unidentified commands": {text: "WITH 1 SELECT 1", want: reasonStructure},
		"several statements":    {text: "SELECT 1; SELECT 2", want: reasonMultiple},
		"data modification":     {text: "UPDATE t SET a = 1", want: reasonModifiesData},
		"row locks":             {text: "SELECT * FROM t FOR UPDATE", want: reasonLocksRows},
		"table creation":        {text: "SELECT * INTO new_t FROM t", want: reasonCreatesTable},
		"not a read":            {text: "VACUUM t", want: reasonNotRead},
		"preview modification":  {text: "UPDATE t SET a = 1 ", previewOnly: true, want: reasonModifiesData},
		"preview read":          {text: "SELECT ", previewOnly: true, want: ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			stmt := viewStatement{text: tc.text, previewOnly: tc.previewOnly, roleOID: 10}
			require.NoError(t, (&statsViewReader{}).classifyText(context.Background(), &stmt))
			assert.Equal(t, tc.want, stmt.refusal)
		})
	}
}
