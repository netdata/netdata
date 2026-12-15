// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// mockConn answers like a MongoDB server of one role, by default 6.0.3. Like the server, it refuses the commands of
// other roles.
type mockConn struct {
	replicaSet bool // a mongod that is a replica set member
	mongos     bool

	status    []byte // the reply to serverStatus
	databases []string

	// The config database of the cluster.
	clusterDBs  []string
	collections map[string]int64 // sharded ones, by database
	chunks      map[string]int64 // by shard

	// failing holds the methods that return an error, "dbStats <database>" for one database.
	failing map[string]bool
	// Edit a reply before it is returned.
	editStatus     func(*documentServerStatus)
	editReplicaSet func(*documentReplSetStatus)
	// onDBStats runs when the statistics of a database are requested.
	onDBStats func()

	connected bool
	closed    int // connections closed
}

func newMockStandalone() *mockConn {
	return &mockConn{
		status:    dataVer6MongodServerStatus,
		databases: []string{"admin", "config", "local"},
		failing:   make(map[string]bool),
	}
}

func newMockReplicaSet() *mockConn {
	m := newMockStandalone()
	m.replicaSet = true
	return m
}

func newMockMongos() *mockConn {
	m := newMockStandalone()
	m.mongos = true
	m.status = dataVer6MongosServerStatus
	m.clusterDBs = []string{"archive", "logs", "shop"}
	// The config database is not in the list of databases, but the server shards its collection of sessions.
	m.collections = map[string]int64{"config": 1, "logs": 1, "shop": 3}
	m.chunks = map[string]int64{"shard0": 2, "shard1": 3}
	return m
}

func (m *mockConn) connect(context.Context, string, time.Duration) error {
	if m.failing["connect"] {
		return errors.New("mock: connect failed")
	}
	m.connected = true
	return nil
}

func (m *mockConn) close(context.Context) error {
	if m.connected {
		m.connected = false
		m.closed++
	}
	return nil
}

func (m *mockConn) database(string) *mongo.Database { return nil }

func (m *mockConn) serverStatus(context.Context) (*documentServerStatus, error) {
	if err := m.refuse("serverStatus", true); err != nil {
		return nil, err
	}

	status, err := decodeReply[documentServerStatus](m.status)
	if err != nil {
		return nil, err
	}
	if !m.replicaSet {
		status.Repl = nil
	}
	if m.editStatus != nil {
		m.editStatus(status)
	}
	return status, nil
}

func (m *mockConn) listDatabaseNames(context.Context) ([]string, error) {
	if err := m.refuse("listDatabaseNames", true); err != nil {
		return nil, err
	}
	return slices.Clone(m.databases), nil
}

func (m *mockConn) dbStats(_ context.Context, database string) (*documentDBStats, error) {
	if m.onDBStats != nil {
		m.onDBStats()
	}
	if err := m.refuse("dbStats", true); err != nil {
		return nil, err
	}
	if err := m.refuse("dbStats "+database, true); err != nil {
		return nil, err
	}
	return decodeReply[documentDBStats](dataVer6DbStats)
}

func (m *mockConn) replSetGetStatus(context.Context) (*documentReplSetStatus, error) {
	if err := m.refuse("replSetGetStatus", m.replicaSet); err != nil {
		return nil, err
	}
	status, err := decodeReply[documentReplSetStatus](dataVer6ReplSetGetStatus)
	if err != nil {
		return nil, err
	}
	if m.editReplicaSet != nil {
		m.editReplicaSet(status)
	}
	return status, nil
}

func (m *mockConn) shardNodes(context.Context) (*shardNodes, error) {
	if err := m.refuse("shardNodes", m.mongos); err != nil {
		return nil, err
	}
	return &shardNodes{
		aware:   2,
		unaware: 1,
	}, nil
}

func (m *mockConn) clusterDatabases(context.Context) ([]string, error) {
	if err := m.refuse("clusterDatabases", m.mongos); err != nil {
		return nil, err
	}
	return slices.Clone(m.clusterDBs), nil
}

func (m *mockConn) shardedCollections(context.Context) (map[string]int64, error) {
	if err := m.refuse("shardedCollections", m.mongos); err != nil {
		return nil, err
	}
	return maps.Clone(m.collections), nil
}

func (m *mockConn) shardChunks(context.Context) (map[string]int64, error) {
	if err := m.refuse("shardChunks", m.mongos); err != nil {
		return nil, err
	}
	return maps.Clone(m.chunks), nil
}

func (m *mockConn) refuse(method string, supported bool) error {
	switch {
	case !m.connected:
		return fmt.Errorf("mock: %s without a connection", method)
	case !supported:
		return fmt.Errorf("mock: %s is not a command of this server", method)
	case m.failing[method]:
		return fmt.Errorf("mock: %s failed", method)
	default:
		return nil
	}
}

func decodeReply[T any](data []byte) (*T, error) {
	var reply T
	if err := bson.UnmarshalExtJSON(data, false, &reply); err != nil {
		return nil, err
	}
	return &reply, nil
}
