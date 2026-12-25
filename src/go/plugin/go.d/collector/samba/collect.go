// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"context"
	"fmt"
	"time"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.queryProfile(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	p, err := c.queryProfile(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(p)

	if !c.metrics.hasCalls() {
		c.Limit("samba:no-calls", 1, 24*time.Hour).
			Info("no charts yet: Samba has not counted any calls. It counts them only when profiling is enabled.")
	}
	return nil
}

// queryProfile runs smbstatus and parses its output. The command cannot be canceled, so the context is checked again
// after it.
func (c *Collector) queryProfile(ctx context.Context) (*profile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, err := c.smbstatus.profile()
	if err != nil {
		return nil, fmt.Errorf("run smbstatus: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parseProfile(output)
}
