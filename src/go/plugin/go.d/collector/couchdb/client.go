// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathNodeStats   = "/_node/%s/_stats"
	urlPathNodeSystem  = "/_node/%s/_system"
	urlPathActiveTasks = "/_active_tasks"
	urlPathDBsInfo     = "/_dbs_info"
)

// checkWelcome makes sure that url points at CouchDB: its root answers {"couchdb":"Welcome"} to anyone.
func (c *Collector) checkWelcome(ctx context.Context) error {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return err
	}

	var welcome struct {
		CouchDB string `json:"couchdb"`
	}
	if err := c.doJSON(req, &welcome); err != nil {
		return fmt.Errorf("check CouchDB welcome page: %w", err)
	}
	if welcome.CouchDB != "Welcome" {
		return errors.New("not a CouchDB endpoint")
	}
	return nil
}

func (c *Collector) fetchNodeStats(ctx context.Context) (*nodeStats, error) {
	return fetchJSON[*nodeStats](ctx, c, fmt.Sprintf(urlPathNodeStats, c.Node))
}

func (c *Collector) fetchNodeSystem(ctx context.Context) (*nodeSystem, error) {
	return fetchJSON[*nodeSystem](ctx, c, fmt.Sprintf(urlPathNodeSystem, c.Node))
}

func (c *Collector) fetchActiveTasks(ctx context.Context) ([]activeTask, error) {
	return fetchJSON[[]activeTask](ctx, c, urlPathActiveTasks)
}

// fetchDBsInfo asks for the configured databases only.
func (c *Collector) fetchDBsInfo(ctx context.Context) ([]dbInfoResult, error) {
	cfg := c.RequestConfig
	cfg.Method = http.MethodPost
	cfg.Body = c.dbsInfoBody
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, urlPathDBsInfo)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	return decodeJSON[[]dbInfoResult](c, req)
}

func fetchJSON[T any](ctx context.Context, c *Collector, urlPath string) (T, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPath)
	if err != nil {
		var zero T
		return zero, err
	}
	return decodeJSON[T](c, req)
}

// decodeJSON decodes into a temporary value, so a failed request returns nothing that was partly decoded. A null
// response is an error too: it must not read as an empty task list.
func decodeJSON[T any](c *Collector, req *http.Request) (T, error) {
	var zero T
	var result *T
	if err := c.doJSON(req, &result); err != nil {
		return zero, err
	}
	if result == nil {
		return zero, fmt.Errorf("'%s' returned null", req.URL.Redacted())
	}
	return *result, nil
}

func (c *Collector) doJSON(req *http.Request, dst any) error {
	return web.DoHTTP(c.httpClient).OnNokCode(readCouchDBError).RequestJSON(req, dst)
}

// readCouchDBError adds the reason that CouchDB gives in the body of a failed request, such as
// {"error":"unauthorized","reason":"You are not a server admin."}, to the error.
func readCouchDBError(resp *http.Response) (bool, error) {
	var body struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Error != "" {
		return false, fmt.Errorf("error '%s', reason '%s'", body.Error, body.Reason)
	}
	return false, nil
}
