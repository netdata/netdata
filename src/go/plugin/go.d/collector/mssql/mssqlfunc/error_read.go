// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	errorEventName = "error_reported"
	errorListLimit = 1000
	// SQL Server records a failed login twice. So many events fill the list even when all of them are failed logins.
	errorEventLimit = 2 * errorListLimit

	errorNumberLoginFailed = 18456
)

// reportedError is an error that SQL Server recorded.
type reportedError struct {
	at        time.Time
	number    int
	severity  int
	state     int
	message   string
	query     string
	queryHash string

	application, login, host, database string
}

// isError tells an error from a message. SQL Server reports both with the same event, and most are messages.
func (e *reportedError) isError() bool {
	const (
		severityError     = 11  // below it are PRINT texts and other information
		numberReadRetried = 825 // a read of the disk failed at first, with severity 10
		numberSlowIO      = 833 // a request to the disk took longer than 15 seconds, with severity 10
	)
	return e.severity >= severityError || e.number == numberReadRetried || e.number == numberSlowIO
}

// errorReader reads the errors that SQL Server recorded in a timeframe.
type errorReader struct {
	db            Queryer
	server        ServerInfo
	log           *logger.Logger
	sessionName   string
	useRingBuffer bool

	after, before time.Time // zero: no limit
}

// errorHistory is what SQL Server recorded in the timeframe.
type errorHistory struct {
	errors     []*reportedError // the newest first
	more       bool             // the list has no room for older ones
	unreadable int
	source     *recordingSource
	gaps       []recordingGap

	missing  []string // what the event session does not record with an error
	health   bool     // system_health supplied the result, directly or as a fallback
	fallback string   // why the configured session could not be used
}

func (r *errorReader) read(ctx context.Context) (*errorHistory, error) {
	name := r.sessionName
	if !r.server.AzureSQLDatabase && strings.EqualFold(name, healthSessionName) {
		name = healthSessionName
	}
	history, reason, err := r.readSession(ctx, name)
	if err != nil {
		return nil, err
	}
	if history == nil && !r.server.AzureSQLDatabase && name != healthSessionName {
		var healthReason string
		history, healthReason, err = r.readSession(ctx, healthSessionName)
		if err != nil {
			return nil, err
		}
		if history != nil {
			history.fallback = reason
		}
		reason += " " + healthReason
	}
	if history == nil {
		return nil, eventsUnavailable("error-info not enabled: " + reason)
	}
	history.finish()
	history.gaps = recordingGaps(r.after, r.before, recordedErrors, history.source)
	return history, nil
}

// readSession returns no history when the event session has nothing to read, with the reason.
func (r *errorReader) readSession(ctx context.Context, name string) (*errorHistory, string, error) {
	session, err := readEventSession(ctx, r.db, r.server, name, errorEventName)
	switch {
	case err != nil:
		return nil, "", err
	case session == nil:
		return nil, fmt.Sprintf("The event session %s was not found.", name), nil
	case !session.hasEvent:
		return nil, fmt.Sprintf("The event session %s does not record errors.", name), nil
	}

	health := session.name == healthSessionName && !r.server.AzureSQLDatabase
	var history *errorHistory
	var reason string
	if !r.useRingBuffer {
		history, reason, err = r.readFiles(ctx, session)
	}
	// system_health has both targets, and its files can be out of reach.
	if err == nil && history == nil && (r.useRingBuffer || health) {
		var ringReason string
		history, ringReason, err = r.readRingBuffer(ctx, session)
		if history != nil {
			history.source.noOlder = strings.TrimSpace(reason + " The ring buffer of SQL Server has no older records.")
		}
		reason = strings.TrimSpace(reason + " " + ringReason)
	}
	if err != nil || history == nil {
		return nil, reason, err
	}
	history.health = health
	if !history.health {
		history.missing, err = r.missingFields(ctx, session.name)
	}
	return history, "", err
}

// A server can have a gigabyte of events, and most of them are no errors. SQL Server compares only the beginning of the
// text of an event, which holds the time, the number and the severity, and sends the text of the newest errors.
//
// SQL Server 2016 has no timestamp_utc.
const queryErrorEvents = `
SELECT TOP (@limit) f.file_name, f.event_data
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL) AS f
CROSS APPLY (SELECT CONVERT(nvarchar(400), f.event_data) COLLATE Latin1_General_BIN2 AS head) AS h
CROSS APPLY (SELECT SUBSTRING(h.head, CHARINDEX(N'timestamp="', h.head) + 11, 24) AS at) AS t
WHERE f.object_name = N'error_reported'
  AND t.at >= @from AND t.at < @to
  AND ` + eventFileMatches + `
  AND (h.head LIKE N'%<data name="severity"><value>[12][1-9]</value>%'
    OR h.head LIKE N'%<data name="severity"><value>20</value>%'
    OR h.head LIKE N'%<data name="error_number"><value>825</value>%'
    OR h.head LIKE N'%<data name="error_number"><value>833</value>%')
ORDER BY t.at DESC;
`

func (r *errorReader) readFiles(ctx context.Context, session *eventSession) (*errorHistory, string, error) {
	name := session.name
	if session.target.filePath == "" {
		return nil, fmt.Sprintf("The event session %s writes no event file.", name), nil
	}
	from, to := "", "~" // before and after all times
	if !r.after.IsZero() {
		from = r.after.UTC().Format(eventTimeLayout)
	}
	if !r.before.IsZero() {
		to = r.before.UTC().Format(eventTimeLayout)
	}

	reader := sessionReader{
		db: r.db,
	}
	files := newEventFileAge(session)
	history := &errorHistory{}
	events := 0
	err := reader.query(
		ctx,
		func(rows *sql.Rows) error {
			var file, event string
			if err := rows.Scan(&file, &event); err != nil {
				return err
			}
			files.add(file)
			history.add(event)
			events++
			return nil
		},
		queryErrorEvents,
		sql.Named("limit", errorEventLimit+1),
		sql.Named("filePath", session.target.filePath),
		sql.Named("files", session.target.likePattern()),
		sql.Named("from", from),
		sql.Named("to", to),
	)
	if err != nil {
		if eventReadAborted(ctx, err) || isPermissionError(err) {
			return nil, "", err
		}
		return nil, r.readFailure("files", name, err), nil
	}
	if err = files.readOldest(ctx, reader); err != nil {
		if eventReadAborted(ctx, err) || isPermissionError(err) {
			return nil, "", err
		}
		// Keep the errors. Only how far back the files go is unknown.
		r.log.Debugf("error-info: cannot read the oldest file of the event session %q: %v", name, err)
		files.oldest = time.Time{}
	}
	history.more = events > errorEventLimit
	history.source = newRecordingSource(name, session, files.oldest, recordedErrors)
	return history, "", nil
}

func (r *errorReader) readRingBuffer(ctx context.Context, session *eventSession) (*errorHistory, string, error) {
	name := session.name
	ring, err := readRingBuffer(ctx, r.db, r.server, name)
	if err != nil {
		if eventReadAborted(ctx, err) || isPermissionError(err) {
			return nil, "", err
		}
		return nil, r.readFailure("ring buffer", name, err), nil
	}
	if ring == nil {
		return nil, fmt.Sprintf("The event session %s does not run, or it has no ring buffer.", name), nil
	}

	history := &errorHistory{
		source: ring.source(name, session, recordedErrors),
	}
	for _, event := range ring.events {
		inRange := !event.at.Before(r.after) && (r.before.IsZero() || event.at.Before(r.before))
		if event.name == errorEventName && (inRange || event.at.IsZero()) {
			history.add(event.text + "</event>")
		}
	}
	return history, "", nil
}

func (r *errorReader) readFailure(what, name string, err error) string {
	r.log.Debugf("error-info: cannot read the %s of the event session %q: %v", what, name, err)
	reason := ""
	if number := sqlErrorNumber(err); number != 0 {
		reason = fmt.Sprintf(" (SQL Server error %d)", number)
	}
	return fmt.Sprintf("SQL Server could not read the %s of the event session %s%s.", what, name, reason)
}

const queryErrorEventActions = `
SELECT a.name
FROM sys.server_event_sessions AS ses
INNER JOIN sys.server_event_session_events AS e ON e.event_session_id = ses.event_session_id
INNER JOIN sys.server_event_session_actions AS a
  ON a.event_session_id = e.event_session_id AND a.event_id = e.event_id
WHERE ses.name = @sessionName AND e.name = N'error_reported';
`

// missingFields returns the columns that stay empty because the event session was created without their actions.
func (r *errorReader) missingFields(ctx context.Context, name string) ([]string, error) {
	recorded := make(map[string]bool)
	err := sessionReader{
		db: r.db,
	}.query(ctx, func(rows *sql.Rows) error {
		var action string
		if err := rows.Scan(&action); err != nil {
			return err
		}
		recorded[action] = true
		return nil
	}, r.server.eventSessionSQL(queryErrorEventActions), sql.Named("sessionName", name))
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, field := range []struct{ action, name string }{
		{"client_app_name", "application"},
		{"server_principal_name", "login"},
		{"client_hostname", "host"},
		{"database_name", "database"},
		{"sql_text", "query"},
	} {
		if !recorded[field.action] {
			missing = append(missing, field.name)
		}
	}
	return missing, nil
}

func (h *errorHistory) add(event string) {
	e, err := parseErrorEvent(event)
	switch {
	case err != nil:
		h.unreadable++
	case e.isError():
		h.errors = append(h.errors, e)
	}
}

func parseErrorEvent(event string) (*reportedError, error) {
	if strings.Contains(event, "&#") {
		event = controlCharacters.ReplaceAllString(event, " ")
	}
	var fields struct {
		Timestamp string `xml:"timestamp,attr"`
		Values    []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value"`
		} `xml:",any"`
	}
	if err := xml.Unmarshal([]byte(event), &fields); err != nil {
		return nil, err
	}
	at, err := time.Parse(eventTimeLayout, fields.Timestamp)
	if err != nil {
		return nil, err
	}

	e := &reportedError{
		at: at,
	}
	for _, field := range fields.Values {
		number, text := 0, strings.TrimSpace(field.Value)
		switch field.Name {
		case "error_number", "severity", "state":
			if number, err = strconv.Atoi(text); err != nil {
				return nil, fmt.Errorf("invalid %s: %w", field.Name, err)
			}
		}
		switch field.Name {
		case "error_number":
			e.number = number
		case "severity":
			e.severity = number
		case "state":
			e.state = number
		case "message":
			e.message = text
		case "sql_text":
			e.query = strmutil.TruncateText(text, maxQueryTextLength)
		case "query_hash":
			e.queryHash = hexQueryHash(text)
		case "client_app_name":
			e.application = text
		case "server_principal_name":
			e.login = text
		case "client_hostname":
			e.host = text
		case "database_name":
			e.database = text
		}
	}
	return e, nil
}

// hexQueryHash returns the hash as Query Store and the plan cache show it, or an empty text when there is none. Events
// have it as a decimal number.
func hexQueryHash(text string) string {
	hash, err := strconv.ParseUint(text, 10, 64)
	if err != nil || hash == 0 {
		return ""
	}
	return fmt.Sprintf("0x%016X", hash)
}

// finish puts the newest errors first, leaves out the copies of failed logins, and cuts the list.
func (h *errorHistory) finish() {
	slices.SortStableFunc(h.errors, func(a, b *reportedError) int { return b.at.Compare(a.at) })
	h.dropLoginCopies()
	if len(h.errors) > errorListLimit {
		h.more = true
		h.errors = h.errors[:errorListLimit]
	}
}

// dropLoginCopies keeps one row for each failed login. SQL Server reports it twice: with the message for the client, and
// with the same message and the reason after it for the error log.
func (h *errorHistory) dropLoginCopies() {
	var logins []*reportedError
	for _, e := range h.errors {
		if e.number == errorNumberLoginFailed {
			logins = append(logins, e)
		}
	}
	// Either edge of the timeframe can split a pair. Match each reason to the closest compatible
	// client report, even when the session did not capture the host and application.
	copies := make(map[*reportedError]bool)
	first := 0
	for i, reason := range logins {
		if reason == nil {
			continue
		}
		for first < i && (logins[first] == nil || logins[first].at.Sub(reason.at) > time.Second) {
			first++
		}
		best, distance := -1, time.Second
		for j := first; j < len(logins); j++ {
			client := logins[j]
			if client == nil {
				continue
			}
			delta := reason.at.Sub(client.at)
			if delta > distance {
				break // the rest are older
			}
			if delta.Abs() <= distance && client.isLoginCopyOf(reason) {
				best, distance = j, delta.Abs()
				if distance == 0 {
					break
				}
			}
		}
		if best >= 0 {
			copies[logins[best]] = true
			logins[i], logins[best] = nil, nil
		}
	}
	if len(copies) > 0 {
		h.errors = slices.DeleteFunc(h.errors, func(e *reportedError) bool { return copies[e] })
	}
}

func (e *reportedError) isLoginCopyOf(reason *reportedError) bool {
	if e.host != "" && reason.host != "" && e.host != reason.host {
		return false
	}
	if e.application != "" && reason.application != "" && e.application != reason.application {
		return false
	}
	return e.message != "" && len(e.message) < len(reason.message) && strings.HasPrefix(reason.message, e.message)
}
