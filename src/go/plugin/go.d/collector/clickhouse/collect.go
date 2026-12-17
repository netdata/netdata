// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const precision = 1000

func (c *Collector) collect(ctx context.Context, publish bool) error {
	if err := c.collectSystemEvents(ctx, publish); err != nil {
		return fmt.Errorf("system.events: %w", err)
	}
	if err := c.collectSystemMetrics(ctx, publish); err != nil {
		return fmt.Errorf("system.metrics: %w", err)
	}
	if err := c.collectSystemAsyncMetrics(ctx, publish); err != nil {
		return fmt.Errorf("system.asynchronous_metrics: %w", err)
	}
	if err := c.collectSystemParts(ctx, publish); err != nil {
		return fmt.Errorf("system.parts: %w", err)
	}
	if err := c.collectSystemDisks(ctx, publish); err != nil {
		return fmt.Errorf("system.disks: %w", err)
	}
	if err := c.collectLongestRunningQueryTime(ctx, publish); err != nil {
		return fmt.Errorf("system.processes: %w", err)
	}
	return ctx.Err()
}

func newQueryRequest(ctx context.Context, cfg web.RequestConfig, query string) (*http.Request, error) {
	req, err := web.NewHTTPRequest(ctx, cfg)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = url.Values{"query": {query}}.Encode()
	return req, nil
}

// queryCSV verifies the SELECT column order before passing reusable rows to visit.
func (c *Collector) queryCSV(ctx context.Context, query string, columns []string, visit func([]string)) error {
	req, err := newQueryRequest(ctx, c.RequestConfig, query)
	if err != nil {
		return err
	}
	return web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) error {
		r := csv.NewReader(body)
		r.ReuseRecord = true
		header, err := r.Read()
		if err != nil {
			return err
		}
		if !slices.Equal(header, columns) {
			return errors.New("unexpected CSV columns")
		}
		// csv.Reader enforces the header width on every subsequent row.
		for {
			row, err := r.Read()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			visit(row)
		}
	})
}
