// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// collect measures each enabled operation once. A failed operation leaves a gap in its own chart and reopens on the
// next cycle; the cycle fails only when every operation fails.
func (c *Collector) collect(ctx context.Context) error {
	var failed []*operationProbe
	var errs []error
	for _, p := range c.probes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.collect(); err != nil {
			failed = append(failed, p)
			errs = append(errs, fmt.Errorf("%s probe: %w", p.spec.op, err))
		}
	}
	if len(failed) > 0 && len(failed) == len(c.probes) {
		return errors.Join(errs...)
	}
	for i, p := range failed {
		c.Limit("ioping:"+string(p.spec.op), 1, time.Hour).Warning(errs[i])
	}
	return ctx.Err()
}

// operationProbe measures one operation and publishes its latency.
type operationProbe struct {
	spec    probeSpec
	latency metrix.SnapshotGauge
	handle  *probeHandle // nil before the first collection and after a failed one
}

func (p *operationProbe) collect() error {
	if p.handle == nil {
		h, err := p.spec.open()
		if err != nil {
			return err
		}
		p.handle = h
	}
	elapsed, err := p.handle.measure()
	if err != nil {
		// Reopen on the next cycle: the destination may have been replaced or repaired.
		return errors.Join(err, p.close())
	}
	p.latency.Observe(elapsed.Seconds())
	return nil
}

func (p *operationProbe) close() error {
	if p.handle == nil {
		return nil
	}
	err := p.handle.close()
	p.handle = nil
	return err
}
