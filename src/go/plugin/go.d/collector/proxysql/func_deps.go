// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"database/sql"
	"errors"
)

type funcDeps struct {
	collector *Collector
}

// A running job has an open pool after Check. A late Function must not reopen it after cleanup.
func (d funcDeps) DB() (*sql.DB, error) {
	c := d.collector
	c.dbMu.Lock()
	defer c.dbMu.Unlock()
	if c.db == nil {
		return nil, errors.New("ProxySQL connection unavailable")
	}
	return c.db, nil
}
