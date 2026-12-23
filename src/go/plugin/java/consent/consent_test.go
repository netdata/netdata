// SPDX-License-Identifier: GPL-3.0-or-later

package consent

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStrictConsent(t *testing.T) {
	stock, err := os.ReadFile("../config/java-activation.conf")
	require.NoError(t, err)
	disabled, err := parse(stock)
	require.NoError(t, err)
	require.False(t, disabled.Enabled)
	require.False(t, disabled.Allows(123))
	p, err := parse([]byte("activation: live\nexclude_uids: [31, 1234]"))
	require.NoError(t, err)
	require.True(t, p.Enabled)
	require.False(t, p.Allows(1234))
	require.True(t, p.Allows(123))
	for _, data := range []string{
		"", "null", "activation: true", "activation: Live",
		"activation: live-v1", "activation: live-v2",
		"activation: live\nactivation: off",
		"activation: live\n---\n{}",
		"activation: live\nexclude_uid: 1",
		"activation: live\nexclude_uids: null",
		"activation: live\nexclude_uids: [1,1]",
		"activation: live\nexclude_uids: [01]",
		"activation: live\nexclude_uids: [0]",
		"activation: live\nexclude_uids: [-1]",
		"activation: live\nexclude_uids: [4294967296]",
		"activation: live\nexclude_uids: [1,~]",
		"activation: live\nexclude_uids: [1,'2']",
		"activation: live\nexclude_uids: [&id 1,*id]",
		"activation: live\n<<: {exclude_uids: [2]}",
	} {
		t.Run(data, func(t *testing.T) {
			p, err := parse([]byte(data))
			require.Error(t, err)
			require.False(t, p.Enabled)
		})
	}
}
