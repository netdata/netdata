// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"maps"
	"slices"
)

// blockingTree resolves the sessions that rows wait for to the rows of those sessions.
type blockingTree struct {
	bySession map[int]*blockingNode
}

type blockingNode struct {
	row      *sessionRow
	parent   *blockingNode
	pending  int // children still to count, -1 once this node is counted
	sessions map[int]struct{}
}

// linkBlockingTree sets parents and counts distinct sessions below each row. Rows are in
// session and request order, which also decides which row becomes the root of a cycle.
func linkBlockingTree(ctx context.Context, rows []*sessionRow) (blockingTree, error) {
	tree := blockingTree{
		bySession: make(map[int]*blockingNode, len(rows)),
	}
	nodes := make([]blockingNode, len(rows))
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return blockingTree{}, err
		}
		nodes[i].row = row
		// Of several requests of one session, the one that waits itself continues the chain.
		current := tree.bySession[row.sessionID]
		if current == nil || (current.row.parentSessionID() == 0 && row.parentSessionID() != 0) {
			tree.bySession[row.sessionID] = &nodes[i]
		}
	}
	for i, row := range rows {
		if parent := tree.bySession[row.parentSessionID()]; parent != nil {
			row.parent = parent.row
			nodes[i].parent = parent
			parent.pending++
		}
	}
	for i := range nodes {
		if err := countFromLeaf(ctx, &nodes[i]); err != nil {
			return blockingTree{}, err
		}
	}
	// Only cycles remain. Cutting one edge creates a leaf. Finish that cycle now
	// so no other member is made a root.
	for i := range nodes {
		node := &nodes[i]
		if node.pending > 0 {
			parent := node.parent
			node.parent, node.row.parent = nil, nil
			parent.pending--
			if err := countFromLeaf(ctx, parent); err != nil {
				return blockingTree{}, err
			}
		}
	}
	return tree, ctx.Err()
}

// circle returns the rows that wait for each other, given the one at the top of their tree. linkBlockingTree removed its
// parent, and the parents of the others lead back to it.
func (t blockingTree) circle(top *sessionRow) map[*sessionRow]bool {
	members := map[*sessionRow]bool{top: true}
	for row := t.bySession[top.parentSessionID()].row; row != top; row = row.parent {
		members[row] = true
	}
	return members
}

// Count each row once, as soon as its last child is counted. Move the smaller set
// into the larger one so a long chain passes a single set up to its root.
func countFromLeaf(ctx context.Context, node *blockingNode) error {
	for node != nil && node.pending == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		node.pending = -1
		id := node.row.sessionID
		// Another request of the same session may be further down the tree.
		node.row.blockedSessions = len(node.sessions)
		if _, own := node.sessions[id]; own {
			node.row.blockedSessions--
		}
		parent := node.parent
		if parent != nil {
			if len(parent.sessions) < len(node.sessions) {
				parent.sessions, node.sessions = node.sessions, parent.sessions
			}
			if parent.sessions == nil {
				parent.sessions = make(map[int]struct{})
			}
			maps.Copy(parent.sessions, node.sessions)
			parent.sessions[id] = struct{}{}
			parent.pending--
		}
		node.sessions = nil
		node = parent
	}
	return nil
}

// limitRows keeps the first rows that fit together with their blockers, in the requested order.
func (t blockingTree) limitRows(ctx context.Context, rows []*sessionRow, limit int) ([]*sessionRow, error) {
	if len(rows) <= limit {
		return rows, ctx.Err()
	}
	keep := make(map[*sessionRow]bool, limit)
	seen := make(map[*sessionRow]bool, limit)
	parents := make([]*sessionRow, 0, limit+1)
	group := make([]*sessionRow, 0, limit+1)
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := limit - len(keep)
		if remaining == 0 {
			break
		}
		if keep[row] {
			continue
		}

		// Even the fallback needs all parents. Reject overlong chains before
		// searching the graph of additional blockers.
		parents = parents[:0]
		for p := row; p != nil && !keep[p] && len(parents) <= remaining; p = p.parent {
			parents = append(parents, p)
		}
		if len(parents) > remaining {
			continue
		}

		clear(seen)
		group = t.addBlockers(ctx, row, group[:0], seen, keep, remaining)
		if len(group) > remaining {
			group = t.fallbackGroup(ctx, parents, group[:0], seen, limit)
			group = slices.DeleteFunc(group, func(r *sessionRow) bool { return keep[r] })
			if len(group) > remaining {
				continue
			}
		}
		for _, member := range group {
			keep[member] = true
		}
	}

	limited := make([]*sessionRow, 0, len(keep))
	for _, row := range rows {
		if keep[row] {
			limited = append(limited, row)
		}
	}
	return limited, ctx.Err()
}

// A waiter may exceed the cap while its parent and all of that parent's blockers
// fit. Start at the highest missing parent. Each step toward the waiter can only
// add blockers, so the first overflow also applies to every row below it.
func (t blockingTree) fallbackGroup(
	ctx context.Context, parents, group []*sessionRow, seen map[*sessionRow]bool, limit int,
) []*sessionRow {
	clear(seen)
	for i := len(parents) - 1; i >= 0; i-- {
		complete := len(group)
		// Traverse kept rows too. A previous fallback may have omitted their blockers.
		group = t.addBlockers(ctx, parents[i], group, seen, nil, limit)
		if len(group) > limit {
			return append(group[:complete], parents[:i+1]...)
		}
	}
	return group
}

// addBlockers extends a complete group with row and its missing blockers. Visit
// only newly added rows and stop at the first one over budget.
func (t blockingTree) addBlockers(
	ctx context.Context, row *sessionRow, group []*sessionRow, seen, keep map[*sessionRow]bool, budget int,
) []*sessionRow {
	if seen[row] {
		return group
	}
	start := len(group)
	group = append(group, row)
	seen[row] = true
	for i := start; i < len(group) && len(group) <= budget && ctx.Err() == nil; i++ {
		for _, blocker := range group[i].blockers {
			next := t.bySession[blocker.sessionID]
			if next == nil || seen[next.row] || keep[next.row] {
				continue
			}
			seen[next.row] = true
			group = append(group, next.row)
			if len(group) > budget {
				return group
			}
		}
	}
	return group
}
