// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControlClient_Associations(t *testing.T) {
	// The fake daemon lists the associations in reverse.
	daemon := &fakeNTPD{
		assocs: []uint16{1, 2, 3, 4, 5, 6, 7, 8},
	}
	client, err := newControlClient(Config{
		Address: serveNTPD(t, daemon),
		Timeout: confopt.Duration(time.Second),
	})
	require.NoError(t, err)
	t.Cleanup(client.close)

	ids, err := client.associations()
	require.NoError(t, err)
	// Ascending IDs make associations that share an address resolve the same way on every discovery.
	assert.Equal(t, []uint16{1, 2, 3, 4, 5, 6, 7, 8}, ids)
}
