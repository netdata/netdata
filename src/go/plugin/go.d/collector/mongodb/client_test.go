// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestReadCounts(t *testing.T) {
	// $sortByCount returns a row for false and another one for documents without the field.
	cursor, err := mongo.NewCursorFromDocuments([]any{
		bson.D{{Key: "_id", Value: false}, {Key: "count", Value: 4}},
		bson.D{{Key: "_id", Value: nil}, {Key: "count", Value: 2}},
		bson.D{{Key: "_id", Value: true}, {Key: "count", Value: 3}},
	}, nil, nil)
	require.NoError(t, err)

	counts, err := readCounts[bool](t.Context(), cursor)

	require.NoError(t, err)
	assert.Equal(t, map[bool]int64{
		true:  3,
		false: 6,
	}, counts)
}
