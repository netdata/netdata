// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

// serverStats is a row of the stats table that describes a server, limited to the fields that the collector uses.
// See https://rethinkdb.com/docs/system-stats/
type serverStats struct {
	ID          statsID          `json:"id"`
	Name        string           `json:"server"`
	QueryEngine queryEngineStats `json:"query_engine"`
	// Error replaces the statistics when the server did not send them in time.
	Error string `json:"error"`
}

func (s *serverStats) timedOut() bool { return s.Error != "" }

// statsID identifies what a row of the stats table describes: its kind, and the UUID of the server or table. Rows about
// a table on a server have a second UUID, which decoding drops.
type statsID [2]string

func (id statsID) kind() string { return id[0] }

func (id statsID) uuid() string { return id[1] }

const statsKindServer = "server"

type queryEngineStats struct {
	ClientConnections int64 `json:"client_connections"`
	ClientsActive     int64 `json:"clients_active"`
	QueriesTotal      int64 `json:"queries_total"`
	ReadDocsTotal     int64 `json:"read_docs_total"`
	WrittenDocsTotal  int64 `json:"written_docs_total"`
}

func (s *queryEngineStats) add(other queryEngineStats) {
	s.ClientConnections += other.ClientConnections
	s.ClientsActive += other.ClientsActive
	s.QueriesTotal += other.QueriesTotal
	s.ReadDocsTotal += other.ReadDocsTotal
	s.WrittenDocsTotal += other.WrittenDocsTotal
}
