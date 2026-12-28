// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"sync"
)

// lazyDB is the SQL pool the Functions of a job share. The first request opens it.
type lazyDB struct {
	deps Deps

	mu sync.Mutex
	db *sql.DB
}

func (l *lazyDB) open(ctx context.Context) (*sql.DB, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.db == nil {
		db, err := l.deps.OpenDB(ctx)
		if err != nil {
			return nil, err
		}
		l.db = db
	}
	return l.db, nil
}

func (l *lazyDB) close() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.db != nil {
		_ = l.db.Close()
		l.db = nil
	}
}
