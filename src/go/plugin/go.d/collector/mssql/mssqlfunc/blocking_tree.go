// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"maps"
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
	tree := blockingTree{bySession: make(map[int]*blockingNode, len(rows))}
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
		group = group[:0]
		for p := row; p != nil && !keep[p] && len(group) <= remaining; p = p.parent {
			group = append(group, p)
		}
		if len(group) > remaining {
			continue
		}
		parents := group
		group = t.withBlockers(ctx, parents, seen, keep, remaining)
		if len(group) > remaining {
			// Fall back to parents only if the row and all its blockers could
			// never fit, even in an empty result. A kept parent may itself
			// have been included without its additional blockers.
			if len(keep) > 0 && len(t.withBlockers(ctx, parents, seen, nil, limit)) <= limit {
				continue
			}
			group = parents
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

// withBlockers extends group with missing blockers, stopping at the first row over budget.
func (t blockingTree) withBlockers(
	ctx context.Context, group []*sessionRow, seen, keep map[*sessionRow]bool, budget int,
) []*sessionRow {
	clear(seen)
	for _, row := range group {
		seen[row] = true
	}
	for i := 0; i < len(group) && ctx.Err() == nil; i++ {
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
