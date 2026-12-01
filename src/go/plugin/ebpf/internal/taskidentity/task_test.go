// SPDX-License-Identifier: GPL-3.0-or-later

package taskidentity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcStatIdentity(t *testing.T) {
	line := "31 (handler ) (worker)) S " + strings.Repeat("0 ", 18) + "1345 0\n"
	stat := parseTaskStat([]byte(line))
	require.NoError(t, stat.Err)
	require.EqualValues(t, 1345, stat.Start)
	require.Equal(t, "handler ) (worker)", stat.Comm)
	require.False(t, stat.Gone)
	require.True(t, parseTaskStat([]byte(strings.Replace(line, ") S ", ") Z ", 1))).Gone)
	require.Error(t, parseTaskStat([]byte("31 (truncated) R 1")).Err)
}
