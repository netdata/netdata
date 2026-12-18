// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// scrape sends the requests of one poll in parallel. It fails only when none of them succeeds; a failed request
// leaves its part of the result nil and logs a warning at most once an hour.
func (c *Collector) scrape(ctx context.Context) (*scrapeResult, error) {
	var res scrapeResult
	var statsErr, systemErr, tasksErr, dbsErr error
	var wg sync.WaitGroup

	wg.Go(func() { res.stats, statsErr = c.fetchNodeStats(ctx) })
	wg.Go(func() { res.system, systemErr = c.fetchNodeSystem(ctx) })
	wg.Go(func() { res.tasks, tasksErr = c.fetchActiveTasks(ctx) })
	if len(c.databases) > 0 {
		wg.Go(func() { res.dbs, dbsErr = c.fetchDBsInfo(ctx) })
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res.empty() {
		return nil, fmt.Errorf("no CouchDB metrics collected: %s", joinErrors(statsErr, systemErr, tasksErr, dbsErr))
	}

	c.warnRequestFailed("node stats", statsErr)
	c.warnRequestFailed("node system", systemErr)
	c.warnRequestFailed("active tasks", tasksErr)
	c.warnRequestFailed("database info", dbsErr)
	c.warnDatabaseErrors(res.dbs)

	return &res, nil
}

// joinErrors keeps the errors on one line: errors.Join separates them with line breaks, which split the log entry.
func joinErrors(errs ...error) string {
	var msgs []string
	for _, err := range errs {
		if err != nil {
			msgs = append(msgs, err.Error())
		}
	}
	return strings.Join(msgs, "; ")
}

func (c *Collector) warnRequestFailed(what string, err error) {
	if err != nil {
		c.Limit("couchdb:"+what, 1, time.Hour).Warningf("failed to collect %s: %v", what, err)
	}
}

// warnDatabaseErrors names the configured databases that CouchDB has no info for, usually because they do not exist.
func (c *Collector) warnDatabaseErrors(dbs []dbInfoResult) {
	var failed []string
	for _, db := range dbs {
		if db.Error != "" {
			failed = append(failed, fmt.Sprintf("'%s' (%s)", db.Key, db.Error))
		}
	}
	if len(failed) > 0 {
		c.Limit("couchdb:database errors", 1, time.Hour).
			Warningf("no info for configured databases: %s", strings.Join(failed, ", "))
	}
}
