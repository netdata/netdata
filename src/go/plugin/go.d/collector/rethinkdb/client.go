// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	"errors"
	"time"

	"gopkg.in/rethinkdb/rethinkdb-go.v6"
)

type rdbConn interface {
	stats(ctx context.Context) ([][]byte, error)
	jobs(ctx context.Context) ([]map[string]any, error)
	close() error
}

func newRethinkdbConn(cfg Config) (rdbConn, error) {
	sess, err := rethinkdb.Connect(rethinkdb.ConnectOpts{
		Address:  cfg.Address,
		Username: cfg.Username,
		Password: cfg.Password,
	})
	if err != nil {
		return nil, err
	}

	client := &rethinkdbClient{
		timeout: cfg.Timeout.Duration(),
		sess:    sess,
	}

	return client, nil
}

type rethinkdbClient struct {
	timeout time.Duration

	sess *rethinkdb.Session
}

func (c *rethinkdbClient) stats(ctx context.Context) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	opts := rethinkdb.RunOpts{
		Context: ctx,
	}

	cur, err := rethinkdb.DB("rethinkdb").Table("stats").Run(c.sess, opts)
	if err != nil {
		return nil, err
	}

	defer func() { _ = cur.Close() }()
	if cur.IsNil() {
		return nil, errors.New("no stats found (cursor is nil)")
	}

	var stats [][]byte
	for {
		bs, ok := cur.NextResponse()
		if !ok {
			break
		}
		stats = append(stats, bs)
	}

	return stats, cur.Err()
}

func (c *rethinkdbClient) jobs(ctx context.Context) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	opts := rethinkdb.RunOpts{
		Context: ctx,
	}

	cur, err := rethinkdb.DB("rethinkdb").Table("jobs").Run(c.sess, opts)
	if err != nil {
		return nil, err
	}

	defer func() { _ = cur.Close() }()
	if cur.IsNil() {
		return nil, errors.New("no jobs found (cursor is nil)")
	}

	var rows []map[string]any
	if err := cur.All(&rows); err != nil {
		return nil, err
	}

	return rows, nil
}

func (c *rethinkdbClient) close() (err error) {
	return c.sess.Close()
}
