// SPDX-License-Identifier: GPL-3.0-or-later

// Package deadlock reads the deadlock graphs that SQL Server records.
package deadlock

import (
	"cmp"
	"encoding/xml"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Deadlock is one set of sessions that waited for each other.
type Deadlock struct {
	Sessions []Session // victims first
}

// Victims returns how many sessions SQL Server chose as deadlock victims.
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
	Database    string // some versions write only the ID

	Statement Statement
	Batch     string // the last batch that the client sent, cut by SQL Server

	Held      []Lock
	Waited    []Lock
	Wait      time.Duration
	BlockedBy []int // sessions that held what this one waited for
	// QueuedBehind are sessions that asked for the same lock before this one and waited too. SQL Server can name such a
	// session instead of the holder, even when the two requests do not conflict, as those of two readers behind a writer.
	// Those in BlockedBy are left out.
	QueuedBehind []int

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
	index int // request in first-seen order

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
	internalSync *process // workers of a single request exchanging data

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
	// Request is set for a process that waits. SQL Server also lists as an owner one that only waits ahead in the queue
	// of the lock. One that converts a lock is listed twice: with the mode that it holds and with the one that it wants.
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

	processes := make(map[string]*process, len(g.Processes))
	requests := make(map[sessionKey]int)
	var workers [][]*process
	for i := range g.Processes {
		p := &g.Processes[i]
		processes[p.ID] = p
		key := sessionKey{p.Session, p.Request}
		index, ok := requests[key]
		if !ok {
			index = len(workers)
			requests[key] = index
			workers = append(workers, nil)
		}
		p.index = index
		workers[index] = append(workers[index], p)
	}

	groups := g.connectedSessions(processes, len(workers))
	sessions := make([]*Session, len(workers))
	sizes := make([]int, len(workers))
	for i := range workers {
		sessions[i] = newSession(workers[i])
		sizes[groups[i]]++
	}
	for _, victim := range g.Victims {
		if p := processes[victim.ID]; p != nil {
			sessions[p.index].Victim = true
		}
	}
	for i := range g.Resources.List {
		r := &g.Resources.List[i]
		// Coordination between workers matters only in a single-request deadlock.
		if p := r.internalSync; p != nil && sizes[groups[p.index]] > 1 {
			continue
		}
		r.addLocks(processes, sessions)
	}
	for _, s := range sessions {
		s.QueuedBehind = slices.DeleteFunc(s.QueuedBehind, func(id int) bool { return slices.Contains(s.BlockedBy, id) })
	}

	var deadlocks []Deadlock
	index := make(map[int]int)
	for i, group := range groups {
		j, ok := index[group]
		if !ok {
			j = len(deadlocks)
			index[group] = j
			deadlocks = append(deadlocks, Deadlock{Sessions: make([]Session, 0, sizes[group])})
		}
		deadlocks[j].Sessions = append(deadlocks[j].Sessions, *sessions[i])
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
	}
	return deadlocks, nil
}

// connectedSessions groups requests that share resources, directly or indirectly.
// A request without any known resource joins the other unconnected requests.
func (g *graph) connectedSessions(processes map[string]*process, count int) []int {
	parent := make([]int, count)
	for i := range parent {
		parent[i] = -1 // no resource
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for i := range g.Resources.List {
		r := &g.Resources.List[i]
		var first *process
		shared := false
		for _, participants := range [][]participant{r.Owners, r.Waiters} {
			for _, part := range participants {
				p := processes[part.Process]
				if p == nil {
					continue
				}
				if parent[p.index] == -1 {
					parent[p.index] = p.index
				}
				if first == nil {
					first = p
				} else if first.index != p.index {
					shared = true
					parent[find(p.index)] = find(first.index)
				}
			}
		}
		if !shared && (r.XMLName.Local == "exchangeEvent" || r.XMLName.Local == "SyncPoint") {
			r.internalSync = first
		}
	}
	loose := -1
	for i := range parent {
		if parent[i] == -1 {
			if loose == -1 {
				loose = i
			}
			parent[i] = loose
		} else {
			parent[i] = find(i)
		}
	}
	return parent
}

// newSession merges the workers of a request. Each of them can lack some attributes.
func newSession(workers []*process) *Session {
	slices.SortStableFunc(workers, func(a, b *process) int {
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
	var databaseID int
	for _, p := range workers {
		s.Application = cmp.Or(s.Application, p.Application)
		s.Host = cmp.Or(s.Host, p.Host)
		s.Login = cmp.Or(s.Login, p.Login)
		databaseID = cmp.Or(databaseID, p.DatabaseID)
		s.Database = cmp.Or(s.Database, p.Database)
		s.Batch = cmp.Or(s.Batch, strings.TrimSpace(p.Batch))
		s.IsolationLevel = cmp.Or(s.IsolationLevel, p.IsolationLevel)
		s.Transaction = cmp.Or(s.Transaction, p.Transaction)
		if s.Statement == (Statement{}) {
			s.Statement = newStatement(p.Frames, p.Batch)
		}
	}
	if s.Database == "" && databaseID > 0 {
		s.Database = "Database ID " + strconv.Itoa(databaseID)
	}
	return s
}

// addLocks adds a resource to the sessions that held it or waited for it.
func (r *resource) addLocks(processes map[string]*process, sessions []*Session) {
	lock := newLock(r)
	if lock.Kind == "applicationlock" && lock.Object == "" {
		for _, waiter := range r.Waiters {
			if p := processes[waiter.Process]; p != nil {
				if lock.Object = applicationLockName(p.WaitResource); lock.Object != "" {
					break
				}
			}
		}
	}

	var holders, queued []int
	for _, owner := range r.Owners {
		p := processes[owner.Process]
		if p == nil {
			continue
		}
		s := sessions[p.index]
		if owner.Request != "" {
			queued = append(queued, s.ID)
			continue
		}
		holders = append(holders, s.ID)
		lock.Mode = owner.Mode
		s.Held = appendNew(s.Held, lock)
	}
	slices.Sort(holders)
	slices.Sort(queued)
	for _, waiter := range r.Waiters {
		p := processes[waiter.Process]
		if p == nil {
			continue
		}
		s := sessions[p.index]
		lock.Mode = waiter.Mode
		if len(s.Waited) == 0 {
			// Only the worker that waits for the lock knows how long that took.
			s.Wait = time.Duration(p.WaitTimeMs) * time.Millisecond
		}
		s.Waited = appendNew(s.Waited, lock)
		s.BlockedBy = appendOthers(s.BlockedBy, holders, s.ID)
		s.QueuedBehind = appendOthers(s.QueuedBehind, queued, s.ID)
	}
}

// appendOthers adds the new IDs, except for the one of the session itself.
func appendOthers(list, ids []int, own int) []int {
	for _, id := range ids {
		if id != own {
			list = appendNew(list, id)
		}
	}
	return list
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
