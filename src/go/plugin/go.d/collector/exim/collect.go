// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package exim

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.queryQueuedEmails(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	emails, err := c.queryQueuedEmails(ctx)
	if err != nil {
		return err
	}
	c.queuedEmails.Observe(float64(emails))
	return nil
}

// queryQueuedEmails runs exim and parses its output. The command cannot be canceled, so the context is checked again
// after it.
func (c *Collector) queryQueuedEmails(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	output, err := c.exim.countQueuedEmails()
	if err != nil {
		return 0, fmt.Errorf("run exim: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	emails, err := strconv.ParseInt(string(bytes.TrimSpace(output)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse the exim output: %w", err)
	}
	return emails, nil
}
