// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathActiveTasks   = "/_active_tasks"
	urlPathOverviewStats = "/_node/%s/_stats"
	urlPathSystemStats   = "/_node/%s/_system"
	urlPathDatabases     = "/_dbs_info"
)

func (c *Collector) scrapeCouchDB(ctx context.Context) (*cdbMetrics, error) {
	var ms cdbMetrics
	var nodeErr, systemErr, taskErr, dbErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		ms.NodeStats, nodeErr = fetch[*cdbNodeStats](ctx, c, fmt.Sprintf(urlPathOverviewStats, c.Node))
	})
	wg.Go(func() {
		ms.NodeSystem, systemErr = fetch[*cdbNodeSystem](ctx, c, fmt.Sprintf(urlPathSystemStats, c.Node))
	})
	wg.Go(func() {
		ms.ActiveTasks, taskErr = fetch[[]cdbActiveTask](ctx, c, urlPathActiveTasks)
	})
	if len(c.databases) > 0 {
		wg.Go(func() {
			ms.DBStats, dbErr = fetch[[]cdbDBStats](ctx, c, urlPathDatabases)
		})
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ms.NodeStats == nil && ms.NodeSystem == nil && ms.ActiveTasks == nil && ms.DBStats == nil {
		return nil, fmt.Errorf("no CouchDB metrics collected: %w", errors.Join(nodeErr, systemErr, taskErr, dbErr))
	}
	c.warnPartial("node stats", nodeErr)
	c.warnPartial("node system", systemErr)
	c.warnPartial("active tasks", taskErr)
	c.warnPartial("database info", dbErr)
	for _, db := range ms.DBStats {
		if db.Error != "" {
			c.Limit("couchdb:database-error", 1, time.Hour).Warning("CouchDB returned an error for a configured database")
			break
		}
	}
	return &ms, nil
}

func (c *Collector) warnPartial(operation string, err error) {
	if err != nil {
		c.Limit("couchdb:"+operation, 1, time.Hour).Warningf("failed to collect %s: %v", operation, err)
	}
}

// Decode into a temporary value so a failed request cannot publish a partially decoded response.
func fetch[T any](ctx context.Context, c *Collector, path string) (T, error) {
	var zero T
	cfg := c.RequestConfig
	if path == urlPathDatabases {
		cfg.Method = http.MethodPost
		cfg.Body = c.dbRequestBody
	}
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, path)
	if err != nil {
		return zero, err
	}
	if path == urlPathDatabases {
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
	}

	var result *T
	if err := requestJSON(c.httpClient, req, &result); err != nil {
		return zero, err
	}
	if result == nil {
		return zero, errors.New("null CouchDB response")
	}
	return *result, nil
}

func (c *Collector) pingCouchDB(ctx context.Context) error {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return err
	}

	var info struct {
		CouchDB string `json:"couchdb"`
	}
	if err := requestJSON(c.httpClient, req, &info); err != nil {
		return fmt.Errorf("check CouchDB welcome page: %w", err)
	}
	if info.CouchDB != "Welcome" {
		return errors.New("not a CouchDB endpoint")
	}
	return nil
}

func requestJSON(client *http.Client, req *http.Request, dst any) error {
	err := web.DoHTTP(client).RequestJSON(req, dst)
	if err != nil && (req.URL.RawQuery != "" || req.URL.User != nil) {
		// HTTP errors can echo the request URL, including credentials in the query.
		return errors.New("CouchDB request failed")
	}
	return err
}
