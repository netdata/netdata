// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_GarnetInfoRequests(t *testing.T) {
	mock := newGarnetMock(dataGarnetInfoCommandstats)
	collr := newTestCollector(t, mock)
	// Make the refresh interval longer than any test run so the "at most one
	// request per interval" assertion does not depend on wall-clock time.
	collr.garnetKeyspace.refreshEvery = time.Hour

	for range 3 {
		assert.NotEmpty(t, collectMetrics(t, collr))
	}

	// keyspace is expensive on Garnet (full store scan): at most one request
	// within the refresh interval; commandstats is requested every cycle.
	assert.Equal(t, map[string]int{"all": 3, "keyspace": 1, "commandstats": 3}, mock.infoCalls)
}

func TestCollector_appendGarnetInfoSections(t *testing.T) {
	trim := func(data []byte) []byte { return []byte(strings.TrimRight(string(data), "\n")) }
	collr := newTestCollector(t, &mockRedisClient{
		info: map[string][]byte{
			"all":          trim(dataGarnetInfoAll),
			"keyspace":     trim(dataGarnetInfoKeyspace),
			"commandstats": trim(dataGarnetInfoCommandstats),
		},
	})

	// base INFO and extra sections without trailing newlines: the join must
	// still put every section on its own lines (exactly one newline boundary,
	// whatever line endings the sections use)
	info := collr.appendGarnetInfoSections(context.Background(), string(trim(dataGarnetInfoAll)))
	assert.Contains(t, info, "\n# Keyspace")
	assert.NotContains(t, info, "\n\n# Keyspace")
	assert.Contains(t, info, "\n# Commandstats")
	assert.NotContains(t, info, "\n\n# Commandstats")

	mx := collectMetrics(t, collr)
	assert.Equal(t, float64(78344192), mx["used_memory_rss"])       // base section parsed
	assert.Equal(t, float64(6), mx[`database_keys{db="db0"}`])      // keyspace section parsed
	assert.Equal(t, float64(1), mx[`command_calls{command="GET"}`]) // commandstats section parsed
}

func TestCollector_GarnetKeyspaceErrorClearsCache(t *testing.T) {
	mock := newGarnetMock(dataGarnetInfoCommandstats)
	collr := newTestCollector(t, mock)
	// interval 0: refresh on every cycle, so the test does not depend on timing
	collr.garnetKeyspace.refreshEvery = 0

	mx := collectMetrics(t, collr)
	assert.Equal(t, float64(6), mx[`database_keys{db="db0"}`])

	delete(mock.info, "keyspace")
	mx = collectMetrics(t, collr)
	assert.NotContains(t, mx, `database_keys{db="db0"}`)

	mx = collectMetrics(t, collr)
	assert.NotContains(t, mx, `database_keys{db="db0"}`)
}

func TestCollector_GarnetCommandstatsError(t *testing.T) {
	mock := newGarnetMock(dataGarnetInfoCommandstats)
	c := newTestCollector(t, mock)
	require.Contains(t, collectMetrics(t, c), `command_calls{command="GET"}`)
	delete(mock.info, "commandstats")
	mx := collectMetrics(t, c)
	want := garnetWantCollected(t, false)
	copyTimeRelatedMetrics(mx, want)
	assert.Equal(t, want, mx)
	mock.info["commandstats"] = dataGarnetInfoCommandstats
	assert.Contains(t, collectMetrics(t, c), `command_calls{command="GET"}`)
}
