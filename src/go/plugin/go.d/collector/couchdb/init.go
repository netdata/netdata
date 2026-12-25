// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"encoding/json"
	"fmt"
	"strings"
)

// initDatabases splits the configured database names and builds the body of the database info request.
func (c *Collector) initDatabases() error {
	names := strings.Fields(c.Databases)
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			return fmt.Errorf("database %q is listed more than once", name)
		}
		seen[name] = true
	}

	body, err := json.Marshal(struct {
		Keys []string `json:"keys"`
	}{Keys: names})
	if err != nil {
		return err
	}

	c.databases = names
	c.dbsInfoBody = string(body)
	return nil
}
