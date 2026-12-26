// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestExchange(t *testing.T) {
	for name, tt := range map[string]struct {
		response     string
		deny         int
		sent, status string
	}{
		"unsupported stack":     {"STACK\n", 0, "", protocol.Blocked},
		"unsupported runtime":   {"CONTACT\nJDK\n", 0, "CONTACT\n", protocol.Blocked},
		"malformed sequence":    {"LOAD\nACK\n", 0, "", protocol.Blocked},
		"contact denied":        {"CONTACT\n", 1, "", protocol.Blocked},
		"withdrawn before load": {"CONTACT\nLOAD\n", 2, "CONTACT\n", protocol.Blocked},
		"existing SDK":          {"CONTACT\nCONFIG\n", 0, "CONTACT\n", protocol.Blocked},
		"load acknowledged":     {"CONTACT\nLOAD\nACK\n", 0, "CONTACT\nLOAD\n", protocol.Attached},
		"no acknowledgement":    {"CONTACT\nLOAD\n", 0, "CONTACT\nLOAD\n", protocol.Unknown},
		"late refusal":          {"CONTACT\nLOAD\nBLOCKED\n", 0, "CONTACT\nLOAD\n", protocol.Unknown},
		"late stack refusal":    {"CONTACT\nLOAD\nSTACK\n", 0, "CONTACT\nLOAD\n", protocol.Unknown},
		"late runtime refusal":  {"CONTACT\nLOAD\nJDK\n", 0, "CONTACT\nLOAD\n", protocol.Unknown},
		"unexpected data":       {"CONTACT\nLOAD\nsecret\n", 0, "CONTACT\nLOAD\n", protocol.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			var sent strings.Builder
			count := 0
			got := exchange(&sent, strings.NewReader(tt.response), func(stage string) error {
				count++
				require.Equal(t, count == 2, stage == loadStage)
				if tt.deny == count {
					return errors.New("withdrawn")
				}
				return nil
			})
			require.Equal(t, tt.sent, sent.String())
			require.Equal(t, tt.status, got.Status)
			require.NotContains(t, got.Detail, "secret")
		})
	}
}
