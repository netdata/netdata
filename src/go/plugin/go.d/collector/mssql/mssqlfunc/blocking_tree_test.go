// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockedRow is the row of a request that waits for the listed sessions, the first one being its parent.
func blockedRow(sessionID, requestID int, blockers ...int) *sessionRow {
	row := &sessionRow{
		sessionID: sessionID,
		requestID: requestID,
	}
	for _, blocker := range blockers {
		row.blockers = append(row.blockers, sessionBlocker{
			sessionID: blocker,
		})
	}
	return row
}

func idleRow(sessionID int) *sessionRow {
	return &sessionRow{
		sessionID:   sessionID,
		sessionOnly: true,
		session:     &sessionInfo{status: "sleeping"},
	}
}

func rowIDs(rows []*sessionRow) string {
	var ids []string
	for _, row := range rows {
		ids = append(ids, runningQueryRowID(row))
	}
	return strings.Join(ids, " ")
}

func TestLinkBlockingTree(t *testing.T) {
	type node struct {
		parent          string
		blockedSessions int
	}
	tests := map[string]struct {
		rows []*sessionRow
		want map[string]node
	}{
		"chain": {
			rows: []*sessionRow{blockedRow(51, 0, 52), blockedRow(52, 0, 60), idleRow(60)},
			want: map[string]node{
				"60":   {"", 2},
				"52:0": {"60", 1},
				"51:0": {"52:0", 0},
			},
		},
		"two roots and a session that is not blocked": {
			rows: []*sessionRow{
				idleRow(50),
				blockedRow(51, 0, 50),
				blockedRow(52, 0, 50),
				idleRow(60),
				blockedRow(61, 0, 60),
				blockedRow(70, 0),
			},
			want: map[string]node{
				"50":   {"", 2},
				"51:0": {"50", 0},
				"52:0": {"50", 0},
				"60":   {"", 1},
				"61:0": {"60", 0},
				"70:0": {"", 0},
			},
		},
		"several blockers: only the first is the parent": {
			rows: []*sessionRow{idleRow(50), blockedRow(51, 0, 60, 50), idleRow(60)},
			want: map[string]node{
				"50":   {"", 0},
				"51:0": {"60", 0},
				"60":   {"", 1},
			},
		},
		"blocker without an ID": {
			rows: []*sessionRow{blockedRow(51, 0, -2)},
			want: map[string]node{
				"51:0": {"", 0},
			},
		},
		"blocker that is gone": {
			rows: []*sessionRow{blockedRow(51, 0, 99)},
			want: map[string]node{
				"51:0": {"", 0},
			},
		},
		"cycle is cut at its first row": {
			rows: []*sessionRow{
				blockedRow(51, 0, 52),
				blockedRow(52, 0, 53),
				blockedRow(53, 0, 51),
				blockedRow(54, 0, 53),
			},
			want: map[string]node{
				"51:0": {"", 3},
				"53:0": {"51:0", 2},
				"52:0": {"53:0", 0},
				"54:0": {"53:0", 0},
			},
		},
		"a session that leads into a cycle does not hide it": {
			rows: []*sessionRow{
				blockedRow(50, 0, 53),
				blockedRow(51, 0, 52),
				blockedRow(52, 0, 53),
				blockedRow(53, 0, 51),
			},
			want: map[string]node{
				"51:0": {"", 3},
				"53:0": {"51:0", 2},
				"52:0": {"53:0", 0},
				"50:0": {"53:0", 0},
			},
		},
		"a blocker with several requests is the one that waits itself": {
			rows: []*sessionRow{blockedRow(51, 0, 52), blockedRow(52, 0), blockedRow(52, 1, 60), idleRow(60)},
			want: map[string]node{
				"51:0": {"52:1", 0},
				"52:0": {"", 0},
				"52:1": {"60", 1},
				"60":   {"", 2},
			},
		},
		"another request of the same session appears below it": {
			rows: []*sessionRow{blockedRow(51, 0, 60), blockedRow(51, 1, 52), blockedRow(52, 0, 51), idleRow(60)},
			want: map[string]node{
				"51:0": {"60", 1},
				"51:1": {"52:0", 0},
				"52:0": {"51:0", 1},
				"60":   {"", 2},
			},
		},
		"requests of one session count once": {
			rows: []*sessionRow{blockedRow(51, 0, 60), blockedRow(51, 1, 60), idleRow(60)},
			want: map[string]node{
				"51:0": {"60", 0},
				"51:1": {"60", 0},
				"60":   {"", 1},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := linkBlockingTree(t.Context(), test.rows)
			require.NoError(t, err)
			got := make(map[string]node)
			for _, row := range test.rows {
				n := node{
					blockedSessions: row.blockedSessions,
				}
				if row.parent != nil {
					n.parent = runningQueryRowID(row.parent)
				}
				got[runningQueryRowID(row)] = n
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestBlockingTree_LimitRows(t *testing.T) {
	tests := map[string]struct {
		rows  []*sessionRow // in the order that was asked for
		limit int
		want  string
	}{
		"everything fits": {
			rows:  []*sessionRow{blockedRow(51, 0), blockedRow(52, 0)},
			limit: 2,
			want:  "51:0 52:0",
		},
		"first rows": {
			rows:  []*sessionRow{blockedRow(53, 0), blockedRow(51, 0), blockedRow(52, 0)},
			limit: 2,
			want:  "53:0 51:0",
		},
		"a blocked session keeps its whole chain, in the order of the rows": {
			rows: []*sessionRow{
				blockedRow(51, 0, 52),
				blockedRow(70, 0),
				blockedRow(71, 0),
				idleRow(60),
				blockedRow(52, 0, 60),
			},
			limit: 4,
			want:  "51:0 70:0 60 52:0",
		},
		"every blocker is kept, not only the parent": {
			rows:  []*sessionRow{blockedRow(51, 0, 60, 61), blockedRow(70, 0), idleRow(60), idleRow(61)},
			limit: 3,
			want:  "51:0 60 61",
		},
		"a session whose blockers do not fit makes room for the next": {
			rows: []*sessionRow{
				blockedRow(70, 0),
				blockedRow(51, 0, 52),
				blockedRow(71, 0),
				blockedRow(52, 0, 60),
				idleRow(60),
			},
			limit: 2,
			want:  "70:0 71:0",
		},
		"more blockers than the limit: only the parents are kept": {
			rows: []*sessionRow{
				blockedRow(51, 0, 60, 61, 62),
				blockedRow(52, 0, 51),
				idleRow(60),
				idleRow(61),
				idleRow(62),
			},
			limit: 3,
			want:  "51:0 52:0 60",
		},
		"row and blockers fit the full limit but not the remaining space": {
			rows: []*sessionRow{
				idleRow(51), idleRow(52), blockedRow(53, 0, 55, 56), idleRow(54), idleRow(55), idleRow(56),
			},
			limit: 4,
			want:  "51 52 54 55",
		},
		"an earlier fallback hid additional blockers of a kept parent": {
			rows: []*sessionRow{
				blockedRow(51, 0, 52, 55, 56, 57), idleRow(52), blockedRow(53, 0, 51, 55, 56),
				idleRow(54), idleRow(55), idleRow(56), idleRow(57),
			},
			limit: 4,
			want:  "51:0 52 53:0 54",
		},
		"an oversized child cannot leave a parent missing a blocker": {
			rows:  []*sessionRow{idleRow(51), blockedRow(54, 0, 53), idleRow(52), blockedRow(53, 0, 51, 52)},
			limit: 3,
			want:  "51 52 53:0",
		},
		"the parent and its additional blocker fit with an oversized child": {
			rows: []*sessionRow{
				blockedRow(54, 0, 53, 55, 56), blockedRow(53, 0, 51, 52),
				idleRow(51), idleRow(55), idleRow(56), idleRow(52),
			},
			limit: 4,
			want:  "54:0 53:0 51 52",
		},
		"a cycle is kept whole": {
			rows:  []*sessionRow{blockedRow(51, 0, 52), blockedRow(70, 0), blockedRow(52, 0, 51)},
			limit: 2,
			want:  "51:0 52:0",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ordered := slices.Clone(test.rows)
			slices.SortFunc(ordered, compareSessionRows)
			tree, err := linkBlockingTree(t.Context(), ordered)
			require.NoError(t, err)
			counts := make(map[*sessionRow]int)
			for _, row := range test.rows {
				counts[row] = row.blockedSessions
			}
			got, err := tree.limitRows(t.Context(), test.rows, test.limit)
			require.NoError(t, err)
			assert.Equal(t, test.want, rowIDs(got))
			for _, row := range got {
				assert.Equal(
					t,
					counts[row],
					row.blockedSessions,
					"the limit must not change the count of %s",
					runningQueryRowID(row),
				)
			}
		})
	}
}

func TestBlockingTree_ParentNeedsEntireLimit(t *testing.T) {
	// The coordinator waits for the root, a worker waits for a chain. The parent
	// and all its blockers fit exactly. Adding its waiter would drop a blocker.
	root := idleRow(51)
	parent := blockedRow(52, 0, 51, 54)
	waiter := blockedRow(53, 0, 52)
	rows := []*sessionRow{root, parent, waiter}
	for id := 54; id < 51+runningQueriesLimit; id++ {
		rows = append(rows, blockedRow(id, 0, id+1))
	}
	rows = append(rows, idleRow(51+runningQueriesLimit))
	tree, err := linkBlockingTree(t.Context(), rows)
	require.NoError(t, err)
	root.hasDuration, root.duration = true, time.Hour
	waiter.hasDuration, waiter.duration = true, time.Minute
	parent.hasDuration, parent.duration = true, time.Second
	sortRunningQueries(rows, runningQueriesSortColumn("duration"))
	got, err := tree.limitRows(t.Context(), rows, runningQueriesLimit)
	require.NoError(t, err)
	require.Len(t, got, runningQueriesLimit)
	assert.False(t, slices.Contains(got, waiter))
	assert.True(t, slices.Contains(got, parent))
	assert.True(t, slices.Contains(got, rows[3]))
}

func TestBlockingTree_Canceled(t *testing.T) {
	rows := []*sessionRow{blockedRow(51, 0, 52), idleRow(52)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := linkBlockingTree(ctx, rows)
	require.ErrorIs(t, err, context.Canceled)

	tree, err := linkBlockingTree(t.Context(), rows)
	require.NoError(t, err)
	for _, limit := range []int{1, 2} {
		_, err := tree.limitRows(ctx, rows, limit)
		require.ErrorIs(t, err, context.Canceled)
	}
}

func BenchmarkBlockingTree_DeepChain(b *testing.B) {
	for _, n := range []int{500, 1000, 2000, 4000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				rows := make([]*sessionRow, n)
				rows[0] = idleRow(51)
				for i := 1; i < n; i++ {
					rows[i] = blockedRow(51+i, 0, 50+i)
					rows[i].wait = sessionWait{waitType: "LCK_M_X", time: time.Duration(i) * time.Second}
				}
				tree, err := linkBlockingTree(b.Context(), rows)
				if err != nil {
					b.Fatal(err)
				}
				sortRunningQueries(rows, runningQueriesSortColumn("waitTime"))
				if _, err := tree.limitRows(b.Context(), rows, runningQueriesLimit); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
