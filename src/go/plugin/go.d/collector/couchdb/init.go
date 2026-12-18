// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) validateConfig(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("URL not set")
	}
	if c.Node == "" {
		return errors.New("'node' not set")
	}
	_, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	return err
}

func (c *Collector) initDatabases() error {
	c.databases = strings.Fields(c.Databases)
	seen := make(map[string]bool, len(c.databases))
	for _, name := range c.databases {
		if seen[name] {
			return errors.New("duplicate database name")
		}
		seen[name] = true
	}

	body, err := json.Marshal(struct {
		Keys []string `json:"keys"`
	}{Keys: c.databases})
	if err != nil {
		return err
	}
	c.dbRequestBody = string(body)
	return nil
}
