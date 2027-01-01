// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Journal fields of a row. The dashboard uses them as column and filter IDs.
const (
	FieldMessage              = "MESSAGE"
	FieldJob                  = "MSSQL_JOB"
	FieldEvent                = "MSSQL_EVENT"
	FieldSource               = "MSSQL_SOURCE"
	FieldSampleID             = "MSSQL_SAMPLE_ID"
	FieldInterval             = "MSSQL_INTERVAL_MS"
	FieldServer               = "MSSQL_SERVER"
	FieldServerStart          = "MSSQL_SERVER_START"
	FieldServerTime           = "MSSQL_SERVER_TIME"
	FieldBlockedSessions      = "MSSQL_BLOCKED_SESSIONS"
	FieldGroupBlockedSessions = "MSSQL_GROUP_BLOCKED_SESSIONS"

	FieldSession          = "MSSQL_SESSION_ID"
	FieldRequest          = "MSSQL_REQUEST_ID"
	FieldLoginTime        = "MSSQL_LOGIN_TIME"
	FieldRole             = "MSSQL_ROLE"
	FieldHead             = "MSSQL_TREE_HEAD"
	FieldApplication      = "MSSQL_APPLICATION"
	FieldHost             = "MSSQL_HOST"
	FieldLogin            = "MSSQL_LOGIN"
	FieldClientAddress    = "MSSQL_CLIENT_ADDRESS"
	FieldDatabase         = "MSSQL_DATABASE"
	FieldStatus           = "MSSQL_STATUS"
	FieldCommand          = "MSSQL_COMMAND"
	FieldWaitType         = "MSSQL_WAIT_TYPE"
	FieldWaitCategory     = "MSSQL_WAIT_CATEGORY"
	FieldWaitTime         = "MSSQL_WAIT_TIME_MS"
	FieldWaitResource     = "MSSQL_WAIT_RESOURCE"
	FieldWorkerActivity   = "MSSQL_WORKER_ACTIVITY"
	FieldBlockedBy        = "MSSQL_BLOCKED_BY"
	FieldRootBlocker      = "MSSQL_ROOT_BLOCKER"
	FieldRootSession      = "MSSQL_ROOT_SESSION_ID"
	FieldRootApplication  = "MSSQL_ROOT_APPLICATION"
	FieldRootHost         = "MSSQL_ROOT_HOST"
	FieldRootLogin        = "MSSQL_ROOT_LOGIN"
	FieldLongestWait      = "MSSQL_LONGEST_WAIT_MS"
	FieldWaitedFor        = "MSSQL_WAITED_FOR"
	FieldRequestStart     = "MSSQL_REQUEST_START"
	FieldDuration         = "MSSQL_DURATION_MS"
	FieldCPUTime          = "MSSQL_CPU_TIME_MS"
	FieldLogicalReads     = "MSSQL_LOGICAL_READS"
	FieldWrites           = "MSSQL_WRITES"
	FieldOpenTransactions = "MSSQL_OPEN_TRANSACTIONS"
	FieldTransactionID    = "MSSQL_TRANSACTION_ID"
	FieldTransactionStart = "MSSQL_TRANSACTION_START"
	FieldIsolationLevel   = "MSSQL_ISOLATION_LEVEL"
	FieldQueryHash        = "MSSQL_QUERY_HASH"
	FieldQuery            = "MSSQL_QUERY"

	FieldSessions       = "MSSQL_SESSIONS"
	FieldHeads          = "MSSQL_TREE_HEADS"
	FieldStoredSessions = "MSSQL_STORED_SESSIONS"
	FieldThreshold      = "MSSQL_BLOCKED_PROCESS_THRESHOLD_MS"

	FieldReason      = "MSSQL_REASON"
	FieldErrorNumber = "MSSQL_ERROR_NUMBER"

	FieldGapFrom       = "MSSQL_GAP_FROM"
	FieldGapTo         = "MSSQL_GAP_TO"
	FieldGapServerFrom = "MSSQL_GAP_SERVER_FROM"
	FieldGapServerTo   = "MSSQL_GAP_SERVER_TO"
	FieldGapResult     = "MSSQL_GAP_RESULT"
	FieldGapSamples    = "MSSQL_GAP_SAMPLES"
	FieldGapMinWait    = "MSSQL_GAP_MIN_WAIT_MS"

	fieldPriority = "PRIORITY"
	// The journal time of a row that was written late is not the time it is about, so readers use this one.
	fieldTime = "_SOURCE_REALTIME_TIMESTAMP"
)

// NoSampleID lets Logs include failures and gaps when filtering by committed sample IDs.
const NoSampleID = "-"

// Values of FieldEvent.
const (
	EventSample  = "sample"
	EventSession = "session"
	EventFailed  = "failed"
	EventGap     = "gap"
)

// Values of FieldSource.
const (
	SourceAgent  = "agent"  // Netdata read the sessions
	SourceReport = "report" // SQL Server reported blocked processes while Netdata did not
)

// Values of FieldRole.
const (
	RoleRootBlocker     = "root blocker"
	RoleBlockedBlocking = "blocked and blocking"
	RoleBlocked         = "blocked"
	RoleRunning         = "running"
)

// Head tells what is at the top of a blocking tree. Only the top row of a tree has one. When the top is not a
// session, the row is the session that waits for it.
type Head string

const (
	HeadSession     Head = "session"                 // the row blocks others and waits for nobody
	HeadTransaction Head = "distributed transaction" // an orphaned one: no session owns it
	HeadRecovery    Head = "deferred recovery"
	HeadLatch       Head = "latch in transition"
	HeadUnknown     Head = "unknown session"
	HeadCircle      Head = "circle" // sessions that wait for each other
)

// RootBlockerSelf is the value of FieldRootBlocker for a session that is at the top of a blocking tree itself.
const RootBlockerSelf = "this session"

var heads = []Head{HeadSession, HeadTransaction, HeadRecovery, HeadLatch, HeadUnknown, HeadCircle}

// Server is an instance of SQL Server from its start to its end. Session, transaction and report numbers are
// comparable only within one.
type Server struct {
	Name string
	// Start is the local time of the server without a zone, so it identifies the instance and is not a point in time.
	Start string
}

// Sample is one look at what the sessions of a server do.
type Sample struct {
	ID       string
	Source   string
	Time     time.Time     // on the clock of the Agent
	Interval time.Duration // the time before Time that the sample stands for
	Server   Server
	// ServerTime is Time on the clock of the server.
	ServerTime time.Time
	// Counts before applying the row limit. Heads counts the top rows of blocking trees.
	Sessions        int
	BlockedSessions int
	Heads           int
	StoredSessions  int
	Threshold       Threshold
}

// Threshold is how long a session must wait for a lock before SQL Server reports it. The zero value means that it is
// not known. A known zero means that SQL Server writes no reports.
type Threshold struct {
	Duration time.Duration
	Known    bool
}

// Session is a request, or a session without one, as a sample found it. Zero times, empty strings and nil pointers
// are values that SQL Server did not give.
type Session struct {
	ID        int
	LoginTime time.Time
	Role      string
	Head      Head // empty below the top of a tree and outside of trees

	Application   string
	Host          string
	Login         string
	ClientAddress string
	Database      string
	Status        string
	Command       string

	WaitType     string
	WaitCategory string
	WaitTime     time.Duration
	WaitResource string
	BlockedBy    string
	// WorkerActivity is what the workers of a parallel query do: a wait type, or waitcategory.CPU when they run or are
	// ready to. The wait above is mostly that of the main thread, which waits for them. It is empty when the sample
	// found no workers, in samples made from reports, and in rows that earlier versions stored.
	WorkerActivity string

	// RootBlocker is the BlockerID of the tree that the row waits in, or RootBlockerSelf. It is empty outside of trees
	// and in rows that earlier versions stored.
	RootBlocker string
	// Root is the session at the top of the tree, for the rows below it.
	Root *Root
	// BlockedSessions counts the sessions below this one in the tree. For the top row of a tree whose top is not a
	// session, it includes that row.
	BlockedSessions int
	// GroupBlockedSessions counts distinct waiters across all trees of
	// this unnamed blocker type. Only their top rows carry it.
	GroupBlockedSessions int
	// LongestWait is the longest wait in the tree. Only its top row has it.
	LongestWait time.Duration
	// WaitedFor has the wait categories of the sessions directly behind the blocker, joined with WaitedForSeparator. Only
	// the top row of a tree has it, and no row that earlier versions stored.
	WaitedFor string

	// Duration is the time since the request started or, for an idle session, since its last request ended.
	Duration time.Duration
	Request  *Request

	OpenTransactions int
	TransactionID    int64 // of the oldest open transaction
	TransactionStart time.Time
	IsolationLevel   string
	Query            string
	QueryHash        string
}

// WaitedForSeparator is between the values of Session.WaitedFor.
const WaitedForSeparator = ", "

// BlockerID identifies the blocker of the tree that has the row at its top. All rows that wait for the blocker store
// it, so Blocking History can link to them. Users see it in both Functions.
func (s *Session) BlockerID() string {
	switch {
	case s.Head != HeadSession:
		return string(s.Head)
	case !s.LoginTime.IsZero():
		return fmt.Sprintf("Session %d (login %s UTC)", s.ID, s.LoginTime.UTC().Format(displayLayout+".000"))
	case s.TransactionID != 0:
		return fmt.Sprintf("Session %d (transaction %d)", s.ID, s.TransactionID)
	default:
		return fmt.Sprintf("Session %d", s.ID)
	}
}

// Idle reports whether the session ran nothing. Its Query is then the last one that it ran.
func (s *Session) Idle() bool { return strings.EqualFold(s.Status, "sleeping") }

// Root names the session at the top of a blocking tree.
type Root struct {
	Session     int
	Application string
	Host        string
	Login       string
}

// Request holds what only a running request has.
type Request struct {
	ID           int
	Start        time.Time
	CPUTime      time.Duration
	LogicalReads int64
	Writes       int64
}

// Failure is a sample that failed. Only the first one is stored, and every change of the reason.
type Failure struct {
	Time   time.Time
	Reason string // never the message of the server, which can hold query text
	// ErrorNumber is the error number of SQL Server, or zero.
	ErrorNumber int
}

// Results of a gap.
const (
	GapOpen       = "open"       // to be filled
	GapComplete   = "complete"   // available reports read without detected loss
	GapIncomplete = "incomplete" // some reports or their rows may be missing
	GapNotFilled  = "not filled"
)

// Gap is a time without samples of the Agent. It has one row when it is found and one when it is closed.
type Gap struct {
	Time       time.Time // when the row was written
	From, To   time.Time // on the clock of the Agent
	Server     Server
	ServerFrom time.Time
	ServerTo   time.Time
	Result     string
	Samples    int // samples made from reports
	// Threshold is known only when it was the same before and after the gap.
	Threshold Threshold
	// MinWait estimates the wait length likely to produce a report (twice the threshold), or zero if unknown.
	MinWait time.Duration
	Reason  string // why the gap is not complete
}

// SampleIDPrefix starts the IDs of the samples that were made from reports for the gap.
func (g *Gap) SampleIDPrefix() string {
	return "r" + strconv.FormatInt(g.From.UnixMicro(), 36) + "-"
}

// row is one journal entry: a sample, one of its sessions, a failure or a gap.
type row struct {
	job       string
	monotonic int64

	sample  *Sample
	session *Session
	failure *Failure
	gap     *Gap
}

// Journal priorities.
const (
	priorityWarning = "4"
	priorityNotice  = "5"
	priorityInfo    = "6"
)

type rowEncoder struct{}

var _ eventjournal.Encoder[*row] = rowEncoder{}

func (rowEncoder) Encode(r *row, f *eventjournal.Fields) error {
	switch {
	case r.session != nil:
		r.encode(f, r.sample.Time, EventSession, r.session.priority(), r.session.message())
		r.sample.encode(f)
		r.session.encode(f)
	case r.sample != nil:
		r.encode(f, r.sample.Time, EventSample, priorityInfo, r.sample.message())
		r.sample.encode(f)
		f.AddInt(FieldSessions, int64(r.sample.Sessions))
		f.AddInt(FieldStoredSessions, int64(r.sample.StoredSessions))
		f.AddInt(FieldHeads, int64(r.sample.Heads))
		f.AddInt(FieldBlockedSessions, int64(r.sample.BlockedSessions))
		r.sample.Threshold.encode(f)
	case r.failure != nil:
		r.encode(f, r.failure.Time, EventFailed, priorityWarning, r.failure.message())
		f.AddString(FieldReason, r.failure.Reason)
		if r.failure.ErrorNumber != 0 {
			f.AddInt(FieldErrorNumber, int64(r.failure.ErrorNumber))
		}
	case r.gap != nil:
		r.encode(f, r.gap.Time, EventGap, priorityWarning, r.gap.message())
		r.gap.encode(f)
	default:
		return errors.New("empty session history row")
	}
	return nil
}

func (r *row) encode(f *eventjournal.Fields, at time.Time, event, priority, message string) {
	f.SetTimestamp(at.UnixMicro(), r.monotonic)
	f.AddInt(fieldTime, at.UnixMicro())
	f.AddString(FieldMessage, message)
	f.AddString(fieldPriority, priority)
	f.AddString(FieldJob, r.job)
	f.AddString(FieldEvent, event)
	if event == EventFailed || event == EventGap {
		f.AddString(FieldSampleID, NoSampleID)
	}
}

func (s *Sample) encode(f *eventjournal.Fields) {
	f.AddString(FieldSampleID, s.ID)
	f.AddString(FieldSource, s.Source)
	addDuration(f, FieldInterval, s.Interval)
	s.Server.encode(f)
	addTime(f, FieldServerTime, s.ServerTime)
}

func (t Threshold) encode(f *eventjournal.Fields) {
	if t.Known {
		addDuration(f, FieldThreshold, t.Duration)
	}
}

func (s Server) encode(f *eventjournal.Fields) {
	addText(f, FieldServer, s.Name)
	addText(f, FieldServerStart, s.Start)
}

func (s *Session) encode(f *eventjournal.Fields) {
	f.AddInt(FieldSession, int64(s.ID))
	addTime(f, FieldLoginTime, s.LoginTime)
	f.AddString(FieldRole, s.Role)
	if s.Head != "" {
		f.AddString(FieldHead, string(s.Head))
		addDuration(f, FieldLongestWait, s.LongestWait)
		addText(f, FieldWaitedFor, s.WaitedFor)
		if s.Head != HeadSession {
			f.AddInt(FieldGroupBlockedSessions, int64(s.GroupBlockedSessions))
		}
	}
	addText(f, FieldApplication, s.Application)
	addText(f, FieldHost, s.Host)
	addText(f, FieldLogin, s.Login)
	addText(f, FieldClientAddress, s.ClientAddress)
	addText(f, FieldDatabase, s.Database)
	addText(f, FieldStatus, s.Status)
	addText(f, FieldCommand, s.Command)
	if s.WaitType != "" {
		f.AddString(FieldWaitType, s.WaitType)
		addText(f, FieldWaitCategory, s.WaitCategory)
		addText(f, FieldWaitResource, s.WaitResource)
	}
	if s.WaitType != "" || s.BlockedBy != "" {
		addDuration(f, FieldWaitTime, s.WaitTime)
	}
	addText(f, FieldBlockedBy, s.BlockedBy)
	addText(f, FieldWorkerActivity, s.WorkerActivity)
	if s.BlockedSessions > 0 {
		f.AddInt(FieldBlockedSessions, int64(s.BlockedSessions))
	}
	addText(f, FieldRootBlocker, s.RootBlocker)
	if root := s.Root; root != nil {
		f.AddInt(FieldRootSession, int64(root.Session))
		addText(f, FieldRootApplication, root.Application)
		addText(f, FieldRootHost, root.Host)
		addText(f, FieldRootLogin, root.Login)
	}
	if s.Request != nil || s.Duration > 0 {
		addDuration(f, FieldDuration, s.Duration)
	}
	if request := s.Request; request != nil {
		f.AddInt(FieldRequest, int64(request.ID))
		addTime(f, FieldRequestStart, request.Start)
		addDuration(f, FieldCPUTime, request.CPUTime)
		f.AddInt(FieldLogicalReads, request.LogicalReads)
		f.AddInt(FieldWrites, request.Writes)
	}
	if s.OpenTransactions > 0 {
		f.AddInt(FieldOpenTransactions, int64(s.OpenTransactions))
	}
	if s.TransactionID != 0 {
		f.AddInt(FieldTransactionID, s.TransactionID)
	}
	addTime(f, FieldTransactionStart, s.TransactionStart)
	addText(f, FieldIsolationLevel, s.IsolationLevel)
	addText(f, FieldQueryHash, s.QueryHash)
	addText(f, FieldQuery, s.Query)
}

func (g *Gap) encode(f *eventjournal.Fields) {
	addTime(f, FieldGapFrom, g.From)
	addTime(f, FieldGapTo, g.To)
	g.Server.encode(f)
	addTime(f, FieldGapServerFrom, g.ServerFrom)
	addTime(f, FieldGapServerTo, g.ServerTo)
	f.AddString(FieldGapResult, g.Result)
	if g.Result != GapOpen {
		f.AddInt(FieldGapSamples, int64(g.Samples))
	}
	g.Threshold.encode(f)
	if g.MinWait > 0 {
		addDuration(f, FieldGapMinWait, g.MinWait)
	}
	addText(f, FieldReason, g.Reason)
}

func (s *Session) priority() string {
	if s.Role == RoleRunning {
		return priorityInfo
	}
	return priorityNotice
}

func (s *Session) message() string {
	var waits string
	if s.BlockedBy != "" {
		waits = fmt.Sprintf("waits %s for %s", s.WaitTime, s.BlockedBy)
		if root := s.Root; root != nil && strconv.Itoa(root.Session) != s.BlockedBy {
			waits += fmt.Sprintf(" (root blocker %d", root.Session)
			if root.Application != "" {
				waits += ", " + root.Application
			}
			waits += ")"
		}
	}
	below := s.BlockedSessions
	if s.Head != "" && s.Head != HeadSession {
		below-- // the row itself
	}
	var blocks string
	if below > 0 {
		blocks = fmt.Sprintf("blocks %d", below)
	}
	switch {
	case waits != "" && blocks != "":
		return s.name() + " " + waits + " and " + blocks
	case blocks != "" && s.Idle():
		return s.idleMessage(blocks)
	case waits != "" || blocks != "":
		return s.name() + " " + waits + blocks
	case s.Command != "":
		return s.name() + " runs " + s.Command
	default:
		return s.name()
	}
}

// idleMessage does not tell the age of the transaction: its start is a field of the row.
func (s *Session) idleMessage(blocks string) string {
	message := s.name() + " is idle"
	if s.OpenTransactions > 0 || !s.TransactionStart.IsZero() {
		message += " with an open transaction"
	}
	message += " and " + blocks
	if s.Query != "" {
		message += ". Its last query may not be the one that took the locks"
	}
	return message
}

// name tells who the session is, such as Session 71 (Checkout, web-1).
func (s *Session) name() string {
	name := fmt.Sprintf("Session %d", s.ID)
	switch {
	case s.Application == "" && s.Host == "":
		return name
	case s.Application == "" || s.Host == "":
		return name + " (" + s.Application + s.Host + ")"
	default:
		return name + " (" + s.Application + ", " + s.Host + ")"
	}
}

func (s *Sample) message() string {
	text := fmt.Sprintf("%d sessions, %d blocked", s.Sessions, s.BlockedSessions)
	if s.StoredSessions < s.Sessions {
		text += fmt.Sprintf("; %d stored", s.StoredSessions)
	}
	return text
}

func (r *Failure) message() string {
	if r.ErrorNumber != 0 {
		return fmt.Sprintf("Sample failed: %s (SQL Server error %d)", r.Reason, r.ErrorNumber)
	}
	return "Sample failed: " + r.Reason
}

func (g *Gap) message() string {
	text := fmt.Sprintf(
		"No samples from %s to %s UTC",
		g.From.UTC().Format(displayLayout),
		g.To.UTC().Format(displayLayout),
	)
	if g.Result == GapOpen {
		return text
	}
	return text + ". " + g.Summary()
}

// Summary says what the history holds for the time of the gap.
func (g *Gap) Summary() string {
	var text string
	switch {
	case g.Result == GapOpen:
		return "The lock waits that SQL Server reported for this time are not read yet"
	case g.Result == GapNotFilled:
		text = "Nothing is known about this time"
	case g.Result != GapComplete || g.MinWait == 0:
		text = "Some lock wait reports may be missing"
	case g.Samples == 0:
		text = "No lock wait reports found in the available files"
	default:
		text = "Read all available lock wait reports without detecting loss"
	}
	if g.Reason != "" {
		text += ": " + g.Reason
	}
	if g.MinWait > 0 && g.Result != GapNotFilled {
		text += fmt.Sprintf(" (SQL Server reporting is best effort, estimated wait threshold %s)", g.MinWait)
	}
	return text
}

// timeLayout keeps the microseconds that identify a row or a gap.
const (
	timeLayout    = "2006-01-02T15:04:05.000000Z07:00"
	displayLayout = "2006-01-02 15:04:05"
)

func addTime(f *eventjournal.Fields, name string, t time.Time) {
	if !t.IsZero() {
		f.AddString(name, t.UTC().Format(timeLayout))
	}
}

func addDuration(f *eventjournal.Fields, name string, d time.Duration) {
	f.AddInt(name, d.Milliseconds())
}

func addText(f *eventjournal.Fields, name, value string) {
	if value != "" {
		f.AddString(name, value)
	}
}
