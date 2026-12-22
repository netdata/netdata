// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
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
		sessionID: sessionID,
		idle:      true,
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
			linkBlockingTree(test.rows)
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
			tree := linkBlockingTree(ordered)
			counts := make(map[*sessionRow]int)
			for _, row := range test.rows {
				counts[row] = row.blockedSessions
			}
			got := tree.limitRows(test.rows, test.limit)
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
