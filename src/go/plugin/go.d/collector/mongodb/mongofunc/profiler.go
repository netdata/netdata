// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var errProfilingDisabled = errors.New("profiling is disabled")

// profiler reads the operations that the MongoDB profiler recorded in a database.
type profiler interface {
	// lastOperationFields returns the field names of the most recent operation.
	lastOperationFields(ctx context.Context, database string) ([]string, error)
	// topOperations returns the operations with the highest values of sortField, or errProfilingDisabled.
	topOperations(ctx context.Context, database, sortField string, limit int) ([]profiledOperation, error)
}

// profiledOperation is a document of system.profile.
// https://www.mongodb.com/docs/manual/reference/database-profiler/
type profiledOperation struct {
	Timestamp   time.Time `bson:"ts"`
	Op          string    `bson:"op"`
	Namespace   string    `bson:"ns"`
	Command     bson.M    `bson:"command"`
	Millis      int64     `bson:"millis"`
	PlanSummary string    `bson:"planSummary"`
	Client      string    `bson:"client"`
	User        string    `bson:"user"`
	AppName     string    `bson:"appName"`

	DocsExamined   int64 `bson:"docsExamined"`
	KeysExamined   int64 `bson:"keysExamined"`
	DocsReturned   int64 `bson:"nreturned"`
	DocsDeleted    int64 `bson:"ndeleted"`
	DocsInserted   int64 `bson:"ninserted"`
	DocsModified   int64 `bson:"nModified"`
	ResponseLength int64 `bson:"responseLength"`
	NumYield       int64 `bson:"numYield"`

	// Written only when they apply to the operation.
	CursorExhausted  *bool `bson:"cursorExhausted"`
	HasSortStage     *bool `bson:"hasSortStage"`
	UsedDisk         *bool `bson:"usedDisk"`
	FromMultiPlanner *bool `bson:"fromMultiPlanner"`
	Replanned        *bool `bson:"replanned"`

	QueryHash          string `bson:"queryHash"`
	PlanCacheKey       string `bson:"planCacheKey"`
	PlanningTimeMicros *int64 `bson:"planningTimeMicros"` // 6.2+
	CPUNanos           *int64 `bson:"cpuNanos"`           // 6.3+, Linux only
	QueryFramework     string `bson:"queryFramework"`     // 7.0+
	QueryShapeHash     string `bson:"queryShapeHash"`     // 8.0+
}

// systemProfile reads the system.profile collection through the client of the job.
type systemProfile struct {
	deps Deps
}

func (p systemProfile) lastOperationFields(ctx context.Context, database string) ([]string, error) {
	db, err := p.database(database)
	if err != nil {
		return nil, err
	}

	var operation bson.D
	newestFirst := options.FindOne().SetSort(bson.D{{Key: "$natural", Value: -1}})
	if err := db.Collection("system.profile").FindOne(ctx, bson.D{}, newestFirst).Decode(&operation); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(operation))
	for _, field := range operation {
		names = append(names, field.Key)
	}
	return names, nil
}

func (p systemProfile) topOperations(
	ctx context.Context,
	database, sortField string,
	limit int,
) ([]profiledOperation, error) {
	db, err := p.database(database)
	if err != nil {
		return nil, err
	}

	// -1 returns the current level without changing it.
	var profiling struct {
		Level int `bson:"was"`
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "profile", Value: -1}}).Decode(&profiling); err != nil {
		return nil, fmt.Errorf("failed to check profiling status: %w", err)
	}
	if profiling.Level == 0 {
		return nil, errProfilingDisabled
	}

	highestFirst := options.Find().SetSort(bson.D{{Key: sortField, Value: -1}}).SetLimit(int64(limit))
	cursor, err := db.Collection("system.profile").Find(ctx, bson.D{}, highestFirst)
	if err != nil {
		return nil, fmt.Errorf("find failed: %w", err)
	}

	var operations []profiledOperation
	if err := cursor.All(ctx, &operations); err != nil { // also closes the cursor
		return nil, fmt.Errorf("cursor.All failed: %w", err)
	}
	return operations, nil
}

func (p systemProfile) database(name string) (*mongo.Database, error) {
	db := p.deps.Database(name)
	if db == nil {
		return nil, errors.New("client not initialized")
	}
	return db, nil
}
