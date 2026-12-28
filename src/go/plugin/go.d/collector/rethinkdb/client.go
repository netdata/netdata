// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	driver "gopkg.in/rethinkdb/rethinkdb-go.v6"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// systemDB is the database with the tables that describe the cluster.
// See https://rethinkdb.com/docs/system-tables/
const systemDB = "rethinkdb"

// dbConn is a connection to a RethinkDB server that collection and Functions share. It reconnects by itself.
type dbConn interface {
	// readSystemTable returns the rows of a table of systemDB, each as a JSON document.
	readSystemTable(ctx context.Context, table string) ([][]byte, error)
	close() error
}

func connectRethinkDB(cfg Config) (dbConn, error) {
	session, err := driver.Connect(driver.ConnectOpts{
		Address:  cfg.Address,
		Username: cfg.Username,
		Password: cfg.Password,
		Timeout:  cfg.Timeout.Duration(),
		// A read of a lost connection opens a new one, which can take the whole timeout. The next poll is the retry.
		NumRetries: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to RethinkDB: %w", describeError(err))
	}
	return &rethinkConn{
		session: session,
	}, nil
}

type rethinkConn struct {
	session *driver.Session
}

func (c *rethinkConn) readSystemTable(ctx context.Context, table string) ([][]byte, error) {
	rows, err := c.readTable(ctx, driver.DB(systemDB).Table(table))
	if err != nil {
		// The driver reports a timeout for a canceled context too.
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read the %s.%s table: %w", systemDB, table, describeError(err))
	}
	return rows, nil
}

func (c *rethinkConn) readTable(ctx context.Context, table driver.Term) ([][]byte, error) {
	cursor, err := table.Run(c.session, driver.RunOpts{
		Context: ctx,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close() }()

	var rows [][]byte
	for {
		row, ok := cursor.NextResponse()
		if !ok {
			return rows, cursor.Err()
		}
		rows = append(rows, row)
	}
}

func (c *rethinkConn) close() error {
	return c.session.Close()
}

// describeError gives the common failures a public message. Netdata hides every other message of a job that takes an
// option, such as its password, from a secret reference.
func describeError(err error) error {
	if errors.Is(err, driver.ErrQueryTimeout) {
		return dyncfg.NewPublicError("query timed out", err)
	}
	if _, ok := errors.AsType[driver.RQLAuthError](err); ok {
		return fmt.Errorf("%w: %v", dyncfg.NewPublicError("login failed", err), err)
	}
	// The driver has a type for every error of a query except a missing permission.
	if _, ok := errors.AsType[driver.RQLRuntimeError](err); ok {
		reason, _, _ := strings.Cut(err.Error(), " in:\n") // the text of the query follows
		return fmt.Errorf("%w: %s", dyncfg.NewPublicError("permission denied", err), reason)
	}
	return err
}
