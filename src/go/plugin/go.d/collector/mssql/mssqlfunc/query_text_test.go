// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTableQueryText_MarksTextsThatSQLCut(t *testing.T) {
	listOf := func(length int) string {
		return "(@" + strings.Repeat("p", length-len("(@ int)")) + " int)"
	}
	statement := strings.Repeat("x", 2*maxQueryTextLength)
	tests := map[string]struct {
		list string
		want string // without the mark
	}{
		"longest list that is left out": {
			list: listOf(maxParameterListLength),
			want: statement,
		},
		"longer list": {
			list: listOf(maxParameterListLength + 1),
			want: listOf(maxParameterListLength + 1),
		},
		"nearly no room for the statement": {
			list: listOf(maxParameterListLength + maxQueryTextLength),
			want: listOf(maxParameterListLength + maxQueryTextLength),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// See queryTextSQL.
			fetched := (tc.list + statement)[:maxParameterListLength+maxQueryTextLength+1]
			assert.Equal(t, tc.want[:maxQueryTextLength-3]+"...", tableQueryText(fetched))
		})
	}
}
