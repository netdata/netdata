// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// sessionRow is a request that runs on the server, or a session without one. Session IDs are
// reused, so only the login time and the request start tell a session or a request from an
// earlier one with the same ID. Zero times and empty strings are values the server did not give.
type sessionRow struct {
	sessionID   int
	requestID   int
	sessionOnly bool // no request sampled, even if the session has since started one

	status       string
	command      string
	requestStart time.Time
	duration     time.Duration // since the request started or, for an idle session, since its last request ended
	hasDuration  bool

	wait     sessionWait
	blockers []sessionBlocker // the one that decides the wait and the parent first
	workers  string           // what the workers of a parallel query do, for the session history

	cpuTime        time.Duration
	logicalReads   int64
	writes         int64
	isolationLevel int
	queryHash      string

	session          *sessionInfo
	databaseID       int
	openTransactions int
	transactionStart time.Time // of the oldest open transaction of the session
	transactionID    int64     // of the same transaction

	textKey sessionTextKey

	// Read by readDetails.
	database      string
	clientAddress string
	text          sessionText

	// Set by linkBlockingTree.
	parent          *sessionRow
	blockedSessions int // sessions below this row in the tree
}

type sessionWait struct {
	waitType string // empty when nothing is waited for
	time     time.Duration
	resource string
}

// sessionBlocker is a session that another one waits for. A negative ID is one of the values
// that SQL Server reports when it cannot name the session, or unknownBlocker.
type sessionBlocker struct {
	sessionID int
	wait      sessionWait
}

type sessionText struct {
	sql       string // empty when the server has none, such as for most system requests
	encrypted bool
	locked    bool // the module that holds the text is being changed
}

type sessionTextKey struct {
	handle string // hexadecimal
	start  int    // first character, from 1
	length int
}

func compareSessionRows(a, b *sessionRow) int {
	return cmp.Or(cmp.Compare(a.sessionID, b.sessionID), cmp.Compare(a.requestID, b.requestID))
}

// parentSessionID is the session that the row waits for, or 0 when there is none to name.
func (r *sessionRow) parentSessionID() int {
	if len(r.blockers) == 0 {
		return 0
	}
	return max(0, r.blockers[0].sessionID)
}

// unknownBlocker is the blocker of a parallel query when there are too many waits to look it up.
const unknownBlocker = math.MinInt32

// latchOwnerNotTracked is the blocker ID of a wait for an asynchronous action, such as reading a
// page from disk. It is common and does not mean that another session blocks this one.
const latchOwnerNotTracked = -5

// isBlocker reports whether the blocker ID of a waiting session names something else that blocks it.
func isBlocker(id, waiting int) bool {
	return id != 0 && id != latchOwnerNotTracked && id != waiting
}

// orderBlockers merges the blocker that a request reports with those its tasks wait for. The
// first one decides the wait to show: a session that can be named goes before one that cannot,
// then the reported one, then the longest wait. A blocked parallel query reports no blocker and
// a parallelism wait, so only its tasks show what it waits for.
func orderBlockers(
	sessionID int, reported observedBlocker, workers []observedBlocker, sessions map[int]*sessionInfo,
) []sessionBlocker {
	slices.SortStableFunc(workers, func(a, b observedBlocker) int {
		return cmp.Or(cmp.Compare(b.wait.time, a.wait.time), cmp.Compare(a.sessionID, b.sessionID))
	})
	blockers := make([]sessionBlocker, 0, len(workers))
	seen := make(map[int]bool)
	add := func(b observedBlocker) {
		id := b.sessionID
		if !isBlocker(id, sessionID) || seen[id] { // workers can also wait for others of the same session
			return
		}
		if owner := sessions[id]; owner != nil && !owner.loginLocal.Equal(b.loginLocal.Time) {
			return
		}
		seen[id] = true
		blockers = append(blockers, b.sessionBlocker)
	}
	add(reported)
	for _, b := range workers {
		add(b)
	}
	slices.SortStableFunc(blockers, func(a, b sessionBlocker) int {
		switch {
		case a.sessionID > 0 && b.sessionID < 0:
			return -1
		case a.sessionID < 0 && b.sessionID > 0:
			return 1
		default:
			return 0
		}
	})
	return blockers
}

// queryText returns what the session runs, or ran last.
func (r *sessionRow) queryText() string {
	switch {
	case r.text.encrypted:
		return "-- Text not available: the module is encrypted"
	case r.text.locked:
		return "-- Text not available: the module is being changed"
	default:
		return cmp.Or(r.text.sql, r.command)
	}
}

// note explains the query of an idle session.
func (r *sessionRow) note() string {
	if !r.sessionOnly || !r.session.sleeping() {
		return ""
	}
	return idleNote("Idle", r.openTransactions, r.transactionStart, r.session.now, r.queryText())
}

// blockedBy names all blockers.
func (r *sessionRow) blockedBy() string {
	names := make([]string, len(r.blockers))
	for i, blocker := range r.blockers {
		names[i] = blockerName(blocker.sessionID)
	}
	return strings.Join(names, ", ")
}

// blockerName explains the IDs that stand for a blocker without a name.
func blockerName(sessionID int) string {
	switch sessionID {
	case -2:
		return "orphaned distributed transaction (-2)"
	case -3:
		return "deferred recovery transaction (-3)"
	case -4:
		return "latch owner in transition (-4)"
	case unknownBlocker:
		return "unknown session"
	default:
		return strconv.Itoa(sessionID)
	}
}

func isolationLevelName(level int) string {
	switch level {
	case 1:
		return "Read Uncommitted"
	case 2:
		return "Read Committed"
	case 3:
		return "Repeatable Read"
	case 4:
		return "Serializable"
	case 5:
		return "Snapshot"
	default:
		return "" // unspecified
	}
}
