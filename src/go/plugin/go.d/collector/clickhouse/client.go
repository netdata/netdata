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

// client sends queries to the HTTP interface of a ClickHouse server.
type client struct {
	httpClient *http.Client
	request    web.RequestConfig
}

func newClient(ctx context.Context, cfg web.HTTPConfig) (*client, error) {
	httpClient, err := web.NewHTTPClient(ctx, cfg.ClientConfig)
	if err != nil {
		return nil, err
	}
	return &client{
		httpClient: httpClient,
		request:    cfg.RequestConfig,
	}, nil
}

// QueryJSON runs a SELECT and decodes its result in the JSON format into dest.
func (c *client) QueryJSON(ctx context.Context, query string, dest any) error {
	req, err := c.newRequest(ctx, query+" FORMAT JSON")
	if err != nil {
		return err
	}
	return web.DoHTTP(c.httpClient).RequestJSON(req, dest)
}

// queryCSV runs a SELECT of the given columns and calls visit for each row. The row slice is reused between calls.
func (c *client) queryCSV(ctx context.Context, query string, columns []string, visit func(row []string)) error {
	req, err := c.newRequest(ctx, query+" FORMAT CSVWithNames")
	if err != nil {
		return err
	}
	return web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) error {
		return readCSV(body, columns, visit)
	})
}

func (c *client) newRequest(ctx context.Context, query string) (*http.Request, error) {
	req, err := web.NewHTTPRequest(ctx, c.request)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = url.Values{
		"query": {query},
	}.Encode()
	return req, nil
}

func (c *client) close() {
	c.httpClient.CloseIdleConnections()
}

func readCSV(body io.Reader, columns []string, visit func(row []string)) error {
	r := csv.NewReader(body)
	r.ReuseRecord = true

	header, err := r.Read()
	if err != nil {
		return fmt.Errorf("read CSV header: %w", err)
	}
	if !slices.Equal(header, columns) {
		return errors.New("unexpected CSV columns")
	}

	// The reader rejects a row that does not have as many fields as the header.
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read CSV row: %w", err)
		}
		visit(row)
	}
}
