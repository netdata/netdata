// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func expectIOCycle(m sqlmock.Sqlmock, rows *ioRows) { expectIOCycleOn(m, rows, standalone) }

func expectIOCycleOn(m sqlmock.Sqlmock, rows *ioRows, server sqlServer) {
	expectInstance(m, server)
	expectDatabases(m)
	expectDatabaseIO(m, rows)
	expectWaits(m)
	expectOptional(m)
	expectJobInventory(m).WillReturnRows(jobRows())
	expectReplication(m)
	expectLocks(m)
}

func TestCollector_DatabaseIOIntervals(t *testing.T) {
	file := func(id int, guid, handle string, reads, stall int64) *ioRows {
		return databaseIORows().AddRow(id, "AppDB", 11000, 1, guid, handle, 0, reads, stall, 0, 0)
	}
	newer := file(5, "a", "h", 104, 1050)
	newer.io.AddRow(5, "AppDB", 11000, 2, "k", 999, 9999, 0, 0)
	for name, test := range map[string]struct {
		second        *ioRows
		rate, latency float64
		gap, idle     bool
	}{
		"some reads":        {second: file(5, "a", "h", 104, 1050), rate: 0.4, latency: 12.5},
		"file not listed":   {second: newer, rate: 0.4, latency: 12.5},
		"fast reads":        {second: file(5, "a", "h", 110, 1000), rate: 1},
		"idle":              {second: file(5, "a", "h", 100, 1000), idle: true},
		"database replaced": {second: file(6, "a", "h", 101, 10000), gap: true},
		"file replaced":     {second: file(5, "b", "h", 101, 10000), gap: true},
		"reopened":          {second: file(5, "a", "k", 101, 10000), gap: true},
		"counters reset":    {second: file(5, "a", "h", 10, 10), gap: true},
		"stall reset":       {second: file(5, "a", "h", 110, 10), gap: true},
		"clock reset":       {second: databaseIORows().AddRow(5, "AppDB", 1, 1, "a", "h", 0, 101, 1100, 0, 0), gap: true},
		"file added":        {second: file(5, "a", "h", 104, 1050).AddRow(5, "AppDB", 11000, 2, "b", "k", 0, 999, 9999, 0, 0), gap: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectIOCycle(m, databaseIORows().AddRow(5, "AppDB", 1000, 1, "a", "h", 0, 100, 1000, 0, 0))
			require.NoError(t, collectCycle(t, c, t.Context()))
			expectIOCycle(m, test.second)
			require.NoError(t, collectCycle(t, c, t.Context()))
			rate, latency := dataRead(t, c)
			if test.gap {
				assert.True(t, math.IsNaN(rate))
				assert.True(t, math.IsNaN(latency))
				return
			}
			assert.Equal(t, test.rate, rate)
			if test.idle {
				assert.True(t, math.IsNaN(latency))
			} else {
				assert.Equal(t, test.latency, latency)
			}
		})
	}
}

func dataRead(t *testing.T, c *Collector) (float64, float64) {
	t.Helper()
	reader := c.MetricStore().Read()
	labels := metrix.Labels{
		"database": "AppDB",
	}
	rate, ok := reader.MeasureSet("database_io_operations", labels)
	require.True(t, ok)
	latency, ok := reader.MeasureSet("database_io_latency", labels)
	require.True(t, ok)
	return rate.Values[0], latency.Values[0]
}

// A rate covers the time since the last reading, but not when that is so long that the average hides what happened.
func TestCollector_DatabaseIOAfterFailures(t *testing.T) {
	denied := errors.New("access denied")
	for name, fail := range map[string]func(sqlmock.Sqlmock){
		"query": func(m sqlmock.Sqlmock) {
			expectSessions(m, standalone)
			m.ExpectQuery(queryDatabaseFiles).WillReturnError(denied)
		},
		"cycle": func(m sqlmock.Sqlmock) { m.ExpectQuery(querySessions).WillReturnError(denied) },
	} {
		for failures := range 4 {
			t.Run(name+" "+strconv.Itoa(failures), func(t *testing.T) {
				c, m := mockCollector(t)
				onlyParts(t, c, "database IO")
				read := func(ms int, reads, stallMS int64) {
					expectSessions(m, standalone)
					expectDatabaseIO(m, appIORows(ms, reads, stallMS, 0, 0, 0, 0, 0, 0))
					require.NoError(t, collectCycle(t, c, t.Context()))
				}
				read(1000, 100, 1000)
				for range failures {
					fail(m)
					_ = collectCycle(t, c, t.Context())
				}
				sampleMS := 11000 + failures*10000
				read(sampleMS, 160, 1300)
				rate, latency := dataRead(t, c)
				if failures < 3 {
					assert.Equal(t, 6.0/float64(failures+1), rate)
					assert.Equal(t, 5.0, latency)
				} else {
					assert.True(t, math.IsNaN(rate) && math.IsNaN(latency), "%v %v", rate, latency)
				}

				read(sampleMS+10000, 170, 1400)
				rate, latency = dataRead(t, c)
				assert.Equal(t, 1.0, rate)
				assert.Equal(t, 10.0, latency)
			})
		}
	}
}

func TestCollector_DatabaseIOGaps(t *testing.T) {
	c, m := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	for i, reads := range []int64{100, 101, 101, 102, 103} {
		server := standalone
		if i == 4 {
			server.started = server.started.Add(time.Minute)
		}
		expectIOCycleOn(m, appIORows(1000+i*10000, reads, 10*reads, 0, 0, 0, 0, 0, 0), server)
		plan := collecttest.CollectPlan(t, c, engine)
		seen := false
		for _, action := range plan.Actions {
			update, ok := action.(chartengine.UpdateChartAction)
			if !ok || !strings.Contains(update.ChartID, "database_io_latency") {
				continue
			}
			seen = true
			require.Len(t, update.Values, 4)
			for _, v := range update.Values {
				wantEmpty := v.Name != "data_read" || i == 0 || i == 2 || i == 4
				assert.Equal(t, wantEmpty, v.IsEmpty, "sample %d, dimension %s", i, v.Name)
			}
		}
		assert.True(t, seen, "latency chart at sample %d", i)
	}
}

func TestCollector_DatabaseIOFileChanges(t *testing.T) {
	c, m := mockCollector(t)
	for i := range int64(4) {
		ms := int(1000 + i*10000)
		files := databaseIORows().AddRow(5, "AppDB", ms, 1, "a", "h", 0, 100+i*250, 1000+i*2500, 0, 0)
		if i < 3 {
			files.AddRow(5, "AppDB", ms, 2, "b", "k", 0, 100+i*50, 1000+i*500, 0, 0)
		}
		files.AddRow(2, "tempdb", ms, 1, nil, nil, 0, 10+i, 20+i*3, 0, 0)
		expectIOCycle(m, files)
		require.NoError(t, collectCycle(t, c, t.Context()))
		reader := c.MetricStore().Read()
		_, ok := reader.Value("database_io_stall_read", metrix.Labels{
			"database": "tempdb",
		})
		assert.False(t, ok)
		if i == 0 {
			continue
		}
		td, ok := reader.MeasureSet("database_io_latency", metrix.Labels{
			"database": "tempdb",
		})
		require.True(t, ok)
		assert.Equal(t, 3.0, td.Values[0])
		rate, latency := dataRead(t, c)
		// The last sample lost a file, but the remaining file was busy enough
		// to keep both database-wide totals increasing.
		if i == 3 {
			assert.True(t, math.IsNaN(rate) && math.IsNaN(latency))
		} else {
			assert.Equal(t, 30.0, rate)
			assert.Equal(t, 10.0, latency)
		}
	}
}
