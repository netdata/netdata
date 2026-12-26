// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// eventSessionState is an event session. The zero value is a server without it.
type eventSessionState struct {
	exists            bool
	noFile            bool
	noEvent           bool
	filtered          bool
	stopped           bool
	started           time.Duration
	dropped           int
	files             []time.Duration // when each was created, the oldest first
	deadlocks         []deadlockEvent // in the last file, or in the first one with firstDeleted
	firstDeleted      bool            // SQL Server deletes the first file after the read of the deadlocks
	err, filesErr     error
	oldestErr, rowErr error
}

type deadlockEvent struct {
	at     time.Duration
	text   string // empty for one outside of the timeframe
	digest []byte
}

func runningSession(age time.Duration, deadlocks ...deadlockEvent) eventSessionState {
	return eventSessionState{
		exists:    true,
		started:   -age,
		files:     []time.Duration{-age},
		deadlocks: deadlocks,
	}
}

var eventTestNow = time.Now().Truncate(time.Second)

func eventTime(at time.Duration) time.Time { return eventTestNow.Add(at) }

func eventFileAt(name string, created time.Duration) string {
	return fmt.Sprintf("/log/%s_0_%d.xel", name, eventTime(created).UnixNano()/100+116_444_736_000_000_000)
}

func (s eventSessionState) expectSession(mock sqlmock.Sqlmock, name, event string) {
	query := mock.ExpectQuery("FROM sys.server_event_sessions AS ses").WithArgs(name, event)
	if s.err != nil {
		query.WillReturnError(s.err)
		return
	}
	rows := sqlmock.NewRows(make([]string, 9))
	if s.exists {
		file, started, target := any("/log/"+name+".xel"), any(nil), any(nil)
		if s.noFile {
			file = nil
		}
		if !s.stopped {
			started = eventTime(s.started)
			if len(s.files) > 0 {
				target = `<EventFileTarget><File name="` + eventFileAt(
					name,
					s.files[len(s.files)-1],
				) + `"/></EventFileTarget>`
			}
		}
		rows.AddRow(eventTime(s.started), 5000, file, !s.noEvent, s.filtered, started, s.dropped, target, name)
	}
	query.WillReturnRows(rows)
}

// timeframeArgs returns the arguments of a request for a timeframe, which can have no end.
func timeframeArgs(timeframe ...time.Duration) []string {
	args := []string{}
	for i, name := range []string{"after", "before"}[:len(timeframe)] {
		args = append(args, fmt.Sprintf("%s:%d", name, eventTime(timeframe[i]).Unix()))
	}
	return args
}
