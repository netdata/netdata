// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// A public line carries itself as the public message, which the log keeps as written when the job's configuration
// holds a secret reference; an advertise failure keeps its encoding error, which holds no configured value.
func TestPublicLine(t *testing.T) {
	_, err := peer.EncodeMeta(peer.Meta{State: 99})
	require.Error(t, err)
	line := publicLine("group %s: advertise: %v", "pollers", err)

	public, ok := dyncfg.PublicMessage(line)
	require.True(t, ok)
	assert.Equal(t, "group pollers: advertise: invalid member state 99", public)
	assert.Equal(t, public, line.Error())
}
