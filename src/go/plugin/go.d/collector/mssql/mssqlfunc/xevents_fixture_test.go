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

var deadlockTestNow = time.Now().Truncate(time.Second)

func deadlockTime(at time.Duration) time.Time { return deadlockTestNow.Add(at) }

func deadlockFileName(name string, created time.Duration) string {
	return fmt.Sprintf("/log/%s_0_%d.xel", name, deadlockTime(created).UnixNano()/100+116_444_736_000_000_000)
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
			started = deadlockTime(s.started)
			if len(s.files) > 0 {
				target = `<EventFileTarget><File name="` + deadlockFileName(name, s.files[len(s.files)-1]) + `"/></EventFileTarget>`
			}
		}
		rows.AddRow(deadlockTime(s.started), 5000, file, !s.noEvent, s.filtered, started, s.dropped, target, name)
	}
	query.WillReturnRows(rows)
}
