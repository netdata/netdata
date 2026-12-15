// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	mongos = "mongos"
)

type mongoConn interface {
	serverStatus(ctx context.Context) (*documentServerStatus, error)
	listDatabaseNames(ctx context.Context) ([]string, error)
	dbStats(ctx context.Context, name string) (*documentDBStats, error)
	database(name string) *mongo.Database
	replSetGetStatus(ctx context.Context) (*documentReplSetStatus, error)
	shardNodes(ctx context.Context) (*documentShardNodesResult, error)
	shardDatabasesPartitioning(ctx context.Context) (*documentPartitionedResult, error)
	shardCollectionsPartitioning(ctx context.Context) (*documentPartitionedResult, error)
	shardChunks(ctx context.Context) ([]documentShardChunks, error)
	initClient(ctx context.Context, uri string, timeout time.Duration) error
	close(ctx context.Context) error
}

type mongoClient struct {
	client  *mongo.Client
	timeout time.Duration
}

func (c *mongoClient) serverStatus(ctx context.Context) (*documentServerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cmd := bson.D{
		{Key: "serverStatus", Value: 1},
		{Key: "repl", Value: 1},
		{Key: "metrics",
			Value: bson.D{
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
			},
		},
	}
	var status *documentServerStatus

	err := c.client.Database("admin").RunCommand(ctx, cmd).Decode(&status)
	if err != nil {
		return nil, err
	}

	return status, nil
}

func (c *mongoClient) listDatabaseNames(ctx context.Context) ([]string, error) {
	if c.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.ListDatabaseNames(ctx, bson.M{})
}

func (c *mongoClient) dbStats(ctx context.Context, name string) (*documentDBStats, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cmd := bson.M{"dbStats": 1}
	var stats documentDBStats

	if err := c.client.Database(name).RunCommand(ctx, cmd).Decode(&stats); err != nil {
		return nil, err
	}

	return &stats, nil
}

func (c *mongoClient) database(name string) *mongo.Database {
	if c.client == nil {
		return nil
	}
	return c.client.Database(name)
}

func (c *mongoClient) replSetGetStatus(ctx context.Context) (*documentReplSetStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var status *documentReplSetStatus
	cmd := bson.M{"replSetGetStatus": 1}

	err := c.client.Database("admin").RunCommand(ctx, cmd).Decode(&status)
	if err != nil {
		return nil, err
	}

	return status, nil
}

func (c *mongoClient) shardNodes(ctx context.Context) (*documentShardNodesResult, error) {
	collection := "shards"
	groupStage := bson.D{{Key: "$sortByCount", Value: "$state"}}

	nodesByState, err := c.shardCollectAggregation(ctx, collection, []bson.D{groupStage})
	if err != nil {
		return nil, err
	}

	return &documentShardNodesResult{nodesByState.True, nodesByState.False}, nil
}

func (c *mongoClient) shardDatabasesPartitioning(ctx context.Context) (*documentPartitionedResult, error) {
	collection := "databases"
	groupStage := bson.D{{Key: "$sortByCount", Value: "$partitioned"}}

	partitioning, err := c.shardCollectAggregation(ctx, collection, []bson.D{groupStage})
	if err != nil {
		return nil, err
	}

	return &documentPartitionedResult{partitioning.True, partitioning.False}, nil
}

func (c *mongoClient) shardCollectionsPartitioning(ctx context.Context) (*documentPartitionedResult, error) {
	collection := "collections"
	matchStage := bson.D{{Key: "$match", Value: bson.D{{Key: "dropped", Value: false}}}}
	countStage := bson.D{
		{Key: "$sortByCount", Value: bson.D{{Key: "$eq", Value: bson.A{"$distributionMode", "sharded"}}}},
	}

	partitioning, err := c.shardCollectAggregation(ctx, collection, []bson.D{matchStage, countStage})
	if err != nil {
		return nil, err
	}

	return &documentPartitionedResult{partitioning.True, partitioning.False}, nil
}

func (c *mongoClient) shardCollectAggregation(
	ctx context.Context,
	collection string,
	aggr []bson.D,
) (*documentAggrResult, error) {
	rows, err := c.dbAggregate(ctx, collection, aggr)
	if err != nil {
		return nil, err
	}

	result := &documentAggrResult{}

	for _, row := range rows {
		if row.Bool {
			result.True = row.Count
		} else {
			result.False = row.Count
		}
	}

	return result, nil
}

func (c *mongoClient) shardChunks(ctx context.Context) ([]documentShardChunks, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	col := c.client.Database("config").Collection("chunks")

	cursor, err := col.Aggregate(ctx, mongo.Pipeline{bson.D{{Key: "$sortByCount", Value: "$shard"}}})
	if err != nil {
		return nil, err
	}

	defer func() { _ = cursor.Close(ctx) }()
	var rows []bson.M
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	shards := make([]documentShardChunks, 0, len(rows))
	for _, row := range rows {
		name, ok := row["_id"].(string)
		if !ok {
			return nil, fmt.Errorf("invalid shard name type %T", row["_id"])
		}
		count, ok := row["count"].(int32)
		if !ok {
			return nil, fmt.Errorf("invalid shard chunk count type %T", row["count"])
		}
		shards = append(shards, documentShardChunks{Shard: name, Chunks: int64(count)})
	}
	return shards, nil
}

func (c *mongoClient) initClient(ctx context.Context, uri string, timeout time.Duration) error {
	if c.client != nil {
		return nil
	}

	c.timeout = timeout

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return err
	}

	ctxPing, cancelPing := context.WithTimeout(ctx, c.timeout)
	defer cancelPing()

	if err := client.Ping(ctxPing, nil); err != nil {
		closeCtx, cancel := context.WithTimeout(ctx, c.timeout)
		defer cancel()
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

func (c *mongoClient) dbAggregate(
	ctx context.Context,
	collection string,
	aggr []bson.D,
) ([]documentAggrResults, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cursor, err := c.client.Database("config").Collection(collection).Aggregate(ctx, aggr)
	if err != nil {
		return nil, err
	}

	defer func() { _ = cursor.Close(ctx) }()

	var rows []documentAggrResults
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}

	return rows, nil
}
