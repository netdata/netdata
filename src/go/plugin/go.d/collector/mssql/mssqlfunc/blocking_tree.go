// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

// blockingTree resolves the sessions that rows wait for to the rows of those sessions.
type blockingTree struct {
	bySession map[int]*sessionRow
}

// linkBlockingTree sets the parent of every row and counts the sessions below it. rows are
// ordered by session and request.
func linkBlockingTree(rows []*sessionRow) blockingTree {
	tree := blockingTree{
		bySession: make(map[int]*sessionRow),
	}
	for _, row := range rows {
		// Of several requests of one session, the one that waits itself continues the chain.
		current := tree.bySession[row.sessionID]
		if current == nil || (current.parentSessionID() == 0 && row.parentSessionID() != 0) {
			tree.bySession[row.sessionID] = row
		}
	}
	for _, row := range rows {
		row.parent = tree.bySession[row.parentSessionID()]
	}
	for _, row := range rows {
		cutCycle(row)
	}

	// The rows of a session follow each other, so the last session that an ancestor counted
	// tells whether another request of this one is already in its count.
	counted := make(map[*sessionRow]int)
	for _, row := range rows {
		for ancestor := row.parent; ancestor != nil; ancestor = ancestor.parent {
			if ancestor.sessionID != row.sessionID && counted[ancestor] != row.sessionID {
				counted[ancestor] = row.sessionID
				ancestor.blockedSessions++
			}
		}
	}
	return tree
}

// cutCycle makes row a root when following the parents leads back to it. Sessions block each
// other in a circle until SQL Server ends a deadlock, and a circle has no root to draw.
func cutCycle(row *sessionRow) {
	seen := make(map[*sessionRow]bool)
	for ancestor := row.parent; ancestor != nil && !seen[ancestor]; ancestor = ancestor.parent {
		if ancestor == row {
			row.parent = nil
			return
		}
		seen[ancestor] = true
	}
}

// limitRows keeps the first rows that fit the limit. A row brings every session that blocks it,
// directly or not. When those alone are more than the limit, it brings only the ones above it in
// the tree, so that it is not missing itself.
func (t blockingTree) limitRows(rows []*sessionRow, limit int) []*sessionRow {
	if len(rows) <= limit {
		return rows
	}
	keep := make(map[*sessionRow]bool)
	for _, row := range rows {
		if len(keep) == limit {
			break
		}
		if keep[row] {
			continue
		}
		group := t.withBlockers(row, keep)
		if len(keep)+len(group) > limit && len(t.withBlockers(row, nil)) > limit {
			group = withParents(row, keep)
		}
		if len(keep)+len(group) > limit {
			continue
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
	return limited
}

// withBlockers returns row and its direct and indirect blockers, without those in keep.
func (t blockingTree) withBlockers(row *sessionRow, keep map[*sessionRow]bool) []*sessionRow {
	group := []*sessionRow{row}
	seen := map[*sessionRow]bool{
		row: true,
	}
	for i := 0; i < len(group); i++ {
		for _, blocker := range group[i].blockers {
			next := t.bySession[blocker.sessionID]
			if next == nil || seen[next] || keep[next] {
				continue
			}
			seen[next] = true
			group = append(group, next)
		}
	}
	return group
}

// withParents returns row and the rows above it, without those in keep.
func withParents(row *sessionRow, keep map[*sessionRow]bool) []*sessionRow {
	group := []*sessionRow{row}
	for ancestor := row.parent; ancestor != nil && !keep[ancestor]; ancestor = ancestor.parent {
		group = append(group, ancestor)
	}
	return group
}
