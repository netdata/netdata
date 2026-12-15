// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type mongoConn interface {
	// connect does nothing when the connection is already open.
	connect(ctx context.Context, uri string, timeout time.Duration) error
	close(ctx context.Context) error
	// database returns nil while the connection is not open.
	database(name string) *mongo.Database

	serverStatus(ctx context.Context) (*documentServerStatus, error)
	listDatabaseNames(ctx context.Context) ([]string, error)
	dbStats(ctx context.Context, database string) (*documentDBStats, error)
	replSetGetStatus(ctx context.Context) (*documentReplSetStatus, error)

	// The config database of a sharded cluster, through mongos.
	shardNodes(ctx context.Context) (*shardNodes, error)
	// clusterDatabases returns the names of the databases the cluster knows, without admin, config and local.
	clusterDatabases(ctx context.Context) ([]string, error)
	// shardedCollections returns the number of sharded collections by database. Databases without any are missing.
	shardedCollections(ctx context.Context) (map[string]int64, error)
	shardChunks(ctx context.Context) (map[string]int64, error)
}

type mongoClient struct {
	client  *mongo.Client
	timeout time.Duration // of each command
}

func (c *mongoClient) connect(ctx context.Context, uri string, timeout time.Duration) error {
	if c.client != nil {
		return nil
	}

	c.timeout = timeout

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return err
	}

	// The driver connects in the background, so only a ping shows whether the server is reachable.
	pingCtx, cancelPing := context.WithTimeout(ctx, c.timeout)
	defer cancelPing()

	if err := client.Ping(pingCtx, nil); err != nil {
		closeCtx, cancelClose := context.WithTimeout(ctx, c.timeout)
		defer cancelClose()
		_ = client.Disconnect(closeCtx)
		return err
	}

	c.client = client

	return nil
}

func (c *mongoClient) close(ctx context.Context) error {
	if c.client == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	if err := c.client.Disconnect(ctx); err != nil {
		return err
	}

	c.client = nil

	return nil
}

func (c *mongoClient) database(name string) *mongo.Database {
	if c.client == nil {
		return nil
	}
	return c.client.Database(name)
}

func (c *mongoClient) serverStatus(ctx context.Context) (*documentServerStatus, error) {
	cmd := bson.D{
		{Key: "serverStatus", Value: 1},
		{Key: "repl", Value: 1},
		// Leave out the metrics no chart uses: they are most of the reply.
		{Key: "metrics", Value: bson.D{
			{Key: "document", Value: true},
			{Key: "cursor", Value: true},
			{Key: "queryExecutor", Value: true},
			{Key: "apiVersions", Value: false},
			{Key: "aggStageCounters", Value: false},
			{Key: "commands", Value: false},
			{Key: "dotsAndDollarsFields", Value: false},
			{Key: "getLastError", Value: false},
			{Key: "mongos", Value: false},
			{Key: "operation", Value: false},
			{Key: "operatorCounters", Value: false},
			{Key: "query", Value: false},
			{Key: "record", Value: false},
			{Key: "repl", Value: false},
			{Key: "storage", Value: false},
			{Key: "ttl", Value: false},
		}},
	}

	var status documentServerStatus
	if err := c.runCommand(ctx, "admin", cmd, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (c *mongoClient) listDatabaseNames(ctx context.Context) ([]string, error) {
	if c.client == nil {
		return nil, errors.New("client not initialized")
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.ListDatabaseNames(ctx, bson.D{})
}

func (c *mongoClient) dbStats(ctx context.Context, database string) (*documentDBStats, error) {
	var stats documentDBStats
	if err := c.runCommand(ctx, database, bson.D{{Key: "dbStats", Value: 1}}, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

func (c *mongoClient) replSetGetStatus(ctx context.Context) (*documentReplSetStatus, error) {
	var status documentReplSetStatus
	if err := c.runCommand(ctx, "admin", bson.D{{Key: "replSetGetStatus", Value: 1}}, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (c *mongoClient) shardNodes(ctx context.Context) (*shardNodes, error) {
	// A shard that takes part in sharding has state 1. MongoDB 8.3 and later do not store the state, because every
	// shard of a cluster takes part.
	isAware := bson.D{{Key: "$ne", Value: bson.A{"$state", 0}}}
	counts, err := countByKey[bool](ctx, c, "shards", bson.D{{Key: "$sortByCount", Value: isAware}})
	if err != nil {
		return nil, err
	}
	return &shardNodes{
		aware:   counts[true],
		unaware: counts[false],
	}, nil
}

func (c *mongoClient) clusterDatabases(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	names := []string{}
	result := c.client.Database("config").Collection("databases").Distinct(ctx, "_id", bson.D{})
	if err := result.Decode(&names); err != nil {
		return nil, err
	}
	return names, nil
}

func (c *mongoClient) shardedCollections(ctx context.Context) (map[string]int64, error) {
	// The cluster lists its sharded collections, with two exceptions.
	isSharded := bson.D{
		// Unsharded collections moved to another shard, in MongoDB 8.0 and later.
		{Key: "unsplittable", Value: bson.D{{Key: "$ne", Value: true}}},
		// Dropped collections, in MongoDB 4.4.
		{Key: "dropped", Value: bson.D{{Key: "$ne", Value: true}}},
	}
	// The name is <database>.<collection>, and only the collection can have more dots.
	nameParts := bson.D{{Key: "$split", Value: bson.A{"$_id", "."}}}
	database := bson.D{{Key: "$arrayElemAt", Value: bson.A{nameParts, 0}}}

	return countByKey[string](ctx, c, "collections",
		bson.D{{Key: "$match", Value: isSharded}},
		bson.D{{Key: "$sortByCount", Value: database}},
	)
}

func (c *mongoClient) shardChunks(ctx context.Context) (map[string]int64, error) {
	return countByKey[string](ctx, c, "chunks", bson.D{{Key: "$sortByCount", Value: "$shard"}})
}

// runCommand decodes the reply of a database command into reply.
func (c *mongoClient) runCommand(ctx context.Context, database string, cmd bson.D, reply any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.Database(database).RunCommand(ctx, cmd).Decode(reply)
}

// countByKey runs a pipeline that ends with $sortByCount on a collection of the config database.
func countByKey[K comparable](
	ctx context.Context,
	c *mongoClient,
	collection string,
	pipeline ...bson.D,
) (map[K]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cursor, err := c.client.Database("config").Collection(collection).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}

	return readCounts[K](ctx, cursor)
}

// readCounts returns the count of each key in the result of $sortByCount. Documents without the field count under the
// zero key, together with those that have its zero value.
func readCounts[K comparable](ctx context.Context, cursor *mongo.Cursor) (map[K]int64, error) {
	var rows []struct {
		Key   K     `bson:"_id"`
		Count int64 `bson:"count"`
	}
	if err := cursor.All(ctx, &rows); err != nil { // also closes the cursor
		return nil, err
	}

	counts := make(map[K]int64, len(rows))
	for _, row := range rows {
		counts[row.Key] += row.Count
	}
	return counts, nil
}
