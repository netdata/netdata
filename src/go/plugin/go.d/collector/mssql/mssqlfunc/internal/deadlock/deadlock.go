// SPDX-License-Identifier: GPL-3.0-or-later

// Package deadlock reads the deadlock graphs that SQL Server records.
package deadlock

import (
	"cmp"
	"encoding/xml"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Deadlock is one set of sessions that waited for each other.
type Deadlock struct {
	Sessions []Session // victims first
	Pattern  Pattern
}

// Victims returns how many sessions SQL Server ended to resolve the deadlock.
func (d *Deadlock) Victims() int {
	n := 0
	for i := range d.Sessions {
		if d.Sessions[i].Victim {
			n++
		}
	}
	return n
}

// Session is a request that took part in a deadlock, with all its parallel workers.
type Session struct {
	ID     int
	Victim bool

	Application string
	Host        string
	Login       string
	DatabaseID  int
	Database    string // some versions write only the ID

	Statement Statement
	Batch     string // the last batch that the client sent, cut by SQL Server

	Held      []Lock
	Waited    []Lock
	Wait      time.Duration
	BlockedBy []int // sessions that held what this one waited for

	IsolationLevel   string // such as "read committed (2)"
	Transaction      string
	OpenTransactions int
	LogUsed          int64
	Priority         int
}

// Lock is a resource with the mode in which a session held or requested it.
type Lock struct {
	Kind   string // the element of the graph, such as keylock
	Object string // the name of the table, or of an application lock
	Index  string
	Mode   string // empty for a resource that is not a lock
}

func (l Lock) String() string {
	var s string
	switch l.Kind {
	case "exchangeEvent":
		s = "data exchange between parallel workers"
	case "SyncPoint":
		s = "synchronization of parallel workers"
	case "threadpool":
		s = "a free worker thread"
	case "ridlock":
		s = l.Mode + " row lock"
	default:
		s = l.Mode + " " + strings.TrimSuffix(l.Kind, "lock") + " lock"
	}
	if l.Object != "" {
		s += " on " + l.Object
	}
	if l.Index != "" {
		s += " (" + l.Index + ")"
	}
	return strings.TrimSpace(s)
}

// graph is the XML of a deadlock report.
type graph struct {
	Victims []struct {
		ID string `xml:"id,attr"`
	} `xml:"victim-list>victimProcess"`
	Processes []process `xml:"process-list>process"`
	Resources struct {
		List []resource `xml:",any"`
	} `xml:"resource-list"`
}

// process is one worker of a request.
type process struct {
	ID               string  `xml:"id,attr"`
	Session          int     `xml:"spid,attr"`
	Request          int     `xml:"sbid,attr"`
	Worker           int     `xml:"ecid,attr"`
	Application      string  `xml:"clientapp,attr"`
	Host             string  `xml:"hostname,attr"`
	Login            string  `xml:"loginname,attr"`
	DatabaseID       int     `xml:"currentdb,attr"`
	Database         string  `xml:"currentdbname,attr"`
	WaitTimeMs       int64   `xml:"waittime,attr"`
	WaitResource     string  `xml:"waitresource,attr"`
	IsolationLevel   string  `xml:"isolationlevel,attr"`
	Transaction      string  `xml:"transactionname,attr"`
	OpenTransactions int     `xml:"trancount,attr"`
	LogUsed          int64   `xml:"logused,attr"`
	Priority         int     `xml:"priority,attr"`
	Frames           []frame `xml:"executionStack>frame"`
	Batch            string  `xml:"inputbuf"`
}

type resource struct {
	XMLName xml.Name
	Object  string `xml:"objectname,attr"`
	Index   string `xml:"indexname,attr"`
	// A lock on a transaction ID, of optimized locking, names the locked row here.
	Underlying struct {
		List []resource `xml:",any"`
	} `xml:"UnderlyingResource"`
	Owners  []participant `xml:"owner-list>owner"`
	Waiters []participant `xml:"waiter-list>waiter"`
}

type participant struct {
	Process string `xml:"id,attr"`
	Mode    string `xml:"mode,attr"`
	// Request is set for a process that waits. SQL Server also lists such processes as owners.
	Request string `xml:"requestType,attr"`
}

type sessionKey struct {
	id, request int
}

// Parse returns the deadlocks of a graph. SQL Server writes one graph for all that it finds at the same time.
func Parse(text string) ([]Deadlock, error) {
	// SQL Server counts both characters of a Windows line end in the offsets of statements. An XML parser makes one
	// character of them unless the first one is escaped.
	text = strings.ReplaceAll(text, "\r", "&#xD;")

	var g graph
	if err := xml.Unmarshal([]byte(text), &g); err != nil {
		return nil, err
	}
	if len(g.Processes) == 0 {
		return nil, errors.New("the deadlock graph has no processes")
	}

	keys := make(map[string]sessionKey, len(g.Processes)) // by process
	workers := make(map[sessionKey][]*process)
	var order []sessionKey
	for i := range g.Processes {
		p := &g.Processes[i]
		key := sessionKey{p.Session, p.Request}
		keys[p.ID] = key
		if workers[key] == nil {
			order = append(order, key)
		}
		workers[key] = append(workers[key], p)
	}
	groups := g.connectedSessions(keys, order)

	sessions := make(map[sessionKey]*Session, len(order))
	for _, key := range order {
		sessions[key] = newSession(workers[key])
	}
	for _, victim := range g.Victims {
		if key, ok := keys[victim.ID]; ok {
			sessions[key].Victim = true
		}
	}
	for i := range g.Resources.List {
		g.addLocks(&g.Resources.List[i], keys, workers, sessions, groups)
	}

	var deadlocks []Deadlock
	index := make(map[sessionKey]int) // of the deadlock, by the first session of a group
	for _, key := range order {
		first := groups[key]
		i, ok := index[first]
		if !ok {
			i = len(deadlocks)
			index[first] = i
			deadlocks = append(deadlocks, Deadlock{})
		}
		deadlocks[i].Sessions = append(deadlocks[i].Sessions, *sessions[key])
	}
	for i := range deadlocks {
		d := &deadlocks[i]
		slices.SortStableFunc(d.Sessions, func(a, b Session) int {
			switch {
			case a.Victim == b.Victim:
				return 0
			case a.Victim:
				return -1
			default:
				return 1
			}
		})
		d.Pattern = newPattern(d.Sessions)
	}
	return deadlocks, nil
}

// connectedSessions returns, for every session, the first session of the group that is connected with it through
// resources. Sessions without a resource make one group.
func (g *graph) connectedSessions(keys map[string]sessionKey, order []sessionKey) map[sessionKey]sessionKey {
	parent := make(map[sessionKey]sessionKey, len(order))
	position := make(map[sessionKey]int, len(order))
	for i, key := range order {
		parent[key], position[key] = key, i
	}
	find := func(key sessionKey) sessionKey {
		for parent[key] != key {
			parent[key] = parent[parent[key]]
			key = parent[key]
		}
		return key
	}
	union := func(a, b sessionKey) {
		a, b = find(a), find(b)
		if position[a] > position[b] {
			a, b = b, a
		}
		parent[b] = a
	}

	loose := make(map[sessionKey]bool, len(order))
	for _, key := range order {
		loose[key] = true
	}
	for i := range g.Resources.List {
		var first *sessionKey
		for _, p := range slices.Concat(g.Resources.List[i].Owners, g.Resources.List[i].Waiters) {
			key, ok := keys[p.Process]
			if !ok {
				continue
			}
			delete(loose, key)
			if first == nil {
				first = &key
			}
			union(*first, key)
		}
	}
	var first *sessionKey
	for _, key := range order {
		if !loose[key] {
			continue
		}
		if first == nil {
			first = &key
		}
		union(*first, key)
	}

	groups := make(map[sessionKey]sessionKey, len(order))
	for _, key := range order {
		groups[key] = find(key)
	}
	return groups
}

// newSession merges the workers of a request. Each of them can lack some attributes.
func newSession(workers []*process) *Session {
	workers = slices.SortedStableFunc(slices.Values(workers), func(a, b *process) int {
		return cmp.Compare(a.Worker, b.Worker)
	})
	first := workers[0]
	s := &Session{
		ID:               first.Session,
		Wait:             time.Duration(first.WaitTimeMs) * time.Millisecond,
		OpenTransactions: first.OpenTransactions,
		LogUsed:          first.LogUsed,
		Priority:         first.Priority,
	}
	for _, p := range workers {
		s.Application = cmp.Or(s.Application, p.Application)
		s.Host = cmp.Or(s.Host, p.Host)
		s.Login = cmp.Or(s.Login, p.Login)
		s.DatabaseID = cmp.Or(s.DatabaseID, p.DatabaseID)
		s.Database = cmp.Or(s.Database, p.Database)
		s.Batch = cmp.Or(s.Batch, strings.TrimSpace(p.Batch))
		s.IsolationLevel = cmp.Or(s.IsolationLevel, p.IsolationLevel)
		s.Transaction = cmp.Or(s.Transaction, p.Transaction)
		if s.Statement == (Statement{}) {
			s.Statement = newStatement(p.Frames, p.Batch)
		}
	}
	return s
}

// addLocks adds a resource to the sessions that held it or waited for it.
func (g *graph) addLocks(
	r *resource,
	keys map[string]sessionKey,
	workers map[sessionKey][]*process,
	sessions map[sessionKey]*Session,
	groups map[sessionKey]sessionKey,
) {
	involved := make(map[sessionKey]bool)
	for _, p := range slices.Concat(r.Owners, r.Waiters) {
		if key, ok := keys[p.Process]; ok {
			involved[key] = true
		}
	}
	if len(involved) == 1 && (r.XMLName.Local == "exchangeEvent" || r.XMLName.Local == "SyncPoint") {
		// The workers of one request coordinate through this resource. That matters only when no other session
		// takes part.
		for key := range involved {
			for other, group := range groups {
				if other != key && group == groups[key] {
					return
				}
			}
		}
	}

	lock := newLock(r)
	if lock.Kind == "applicationlock" {
		for _, p := range r.Waiters {
			for _, worker := range workers[keys[p.Process]] {
				if worker.ID == p.Process {
					lock.Object = cmp.Or(lock.Object, applicationLockName(worker.WaitResource))
				}
			}
		}
	}

	holders := make(map[int]bool)
	for _, p := range r.Owners {
		key, ok := keys[p.Process]
		if !ok || p.Request != "" {
			continue
		}
		holders[key.id] = true
		lock.Mode = p.Mode
		sessions[key].Held = appendNew(sessions[key].Held, lock)
	}
	for _, p := range r.Waiters {
		key, ok := keys[p.Process]
		if !ok {
			continue
		}
		s := sessions[key]
		lock.Mode = p.Mode
		if len(s.Waited) == 0 {
			// Only the worker that waits for the lock knows how long that took.
			for _, worker := range workers[key] {
				if worker.ID == p.Process {
					s.Wait = time.Duration(worker.WaitTimeMs) * time.Millisecond
				}
			}
		}
		s.Waited = appendNew(s.Waited, lock)
		for _, id := range slices.Sorted(maps.Keys(holders)) {
			if id != key.id {
				s.BlockedBy = appendNew(s.BlockedBy, id)
			}
		}
	}
}

func newLock(r *resource) Lock {
	lock := Lock{
		Kind:   r.XMLName.Local,
		Object: r.Object,
		Index:  r.Index,
	}
	for i := range r.Underlying.List {
		lock.Object = cmp.Or(lock.Object, r.Underlying.List[i].Object)
		lock.Index = cmp.Or(lock.Index, r.Underlying.List[i].Index)
	}
	return lock
}

// applicationLockResource matches a wait resource such as "APPLICATION: 5:0:[invoice 7]:(dda19f28)".
var applicationLockResource = regexp.MustCompile(`(?s)^APPLICATION: \d+:\d+:\[(.*)\]:\(`)

func applicationLockName(waitResource string) string {
	if match := applicationLockResource.FindStringSubmatch(waitResource); match != nil {
		return match[1]
	}
	return ""
}

func appendNew[T comparable](list []T, value T) []T {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}
