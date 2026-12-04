// SPDX-License-Identifier: GPL-3.0-or-later

package statusfunc

import (
	"context"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishingDeps publishes a member while the snapshot is taken, as a group
// starting concurrently with the request does.
type publishingDeps struct {
	clock *time.Time
}

func (d publishingDeps) Groups() []status.Group {
	*d.clock = d.clock.Add(time.Second)
	return []status.Group{{
		Name: "pollers",
		Members: []status.MemberState{{
			Member: status.Member{
				ID:   "id",
				Name: "poller-a",
			},
			Role:  status.RoleActive,
			Epoch: 1,
			Since: *d.clock,
		}},
	}}
}

func TestTimeInRoleIsNeverNegative(t *testing.T) {
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := New(publishingDeps{clock: &clock}).(*handler)
	h.now = func() time.Time { return clock }

	resp := h.Handle(context.Background(), methodStatus, nil)
	require.Equal(t, 200, resp.Status)
	rows, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(0), rows[0][9], "Time In Role")
}
