// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"context"
	"errors"
)

// ErrNotConnected is what Deps returns while the job has no connection.
var ErrNotConnected = errors.New("not connected to RethinkDB")

// Deps defines the dependency surface required by the Function handlers.
type Deps interface {
	// Jobs returns the rows of the jobs table.
	Jobs(ctx context.Context) ([]Job, error)
}

// Job is a row of the jobs table: a query, or background work such as a disk compaction.
// See https://rethinkdb.com/docs/system-jobs/
type Job struct {
	ID          []string `json:"id"` // the type and a UUID
	Type        string   `json:"type"`
	DurationSec float64  `json:"duration_sec"`
	Servers     []string `json:"servers"`
	Info        JobInfo  `json:"info"`
}

// JobInfo has the details of a query. They are empty for other jobs.
type JobInfo struct {
	Query         string `json:"query"`
	User          string `json:"user"`
	ClientAddress string `json:"client_address"`
	ClientPort    int64  `json:"client_port"`
}
