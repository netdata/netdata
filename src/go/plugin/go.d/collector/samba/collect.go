// SPDX-License-Identifier: GPL-3.0-or-later

package samba

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"time"
)

func (c *Collector) readProfile(ctx context.Context) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := c.exec.profile()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, fmt.Errorf("smbstatus profile: %w", err)
	}

	counters := c.profileCounters(data)
	// The first successful profile, usually from Check, fixes the operations for the life of the job.
	metrics := c.metrics
	if metrics == nil {
		metrics = newProfileMetrics(c.store, counters)
	}

	values := make([]float64, len(metrics.fields))
	for i := range values {
		values[i] = math.NaN()
	}
	found := false
	for key, value := range counters {
		found = true
		if i, ok := metrics.fields[string(key)]; ok {
			values[i] = value
		}
	}
	if !found {
		return nil, errors.New("unexpected smbstatus profile response: no metrics found")
	}
	c.metrics = metrics
	return values, nil
}

// profileCounters yields the cumulative syscall and SMB2 totals from smbstatus -P.
func (c *Collector) profileCounters(data []byte) iter.Seq2[[]byte, float64] {
	return func(yield func([]byte, float64) bool) {
		for line := range bytes.Lines(data) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("syscall_")) && !bytes.HasPrefix(line, []byte("smb2_")) {
				continue
			}
			key, value, ok := bytes.Cut(line, []byte(":"))
			if !ok {
				c.Limit("samba:profile:separator", 1, time.Hour).Debug("skipping smbstatus profile row with missing separator")
				continue
			}
			key = bytes.TrimSpace(key)
			if !bytes.HasSuffix(key, []byte("count")) && !bytes.HasSuffix(key, []byte("bytes")) {
				continue
			}
			v, err := strconv.ParseInt(string(bytes.TrimSpace(value)), 10, 64)
			if err != nil {
				c.Limit("samba:profile:integer", 1, time.Hour).Debug("skipping smbstatus profile counter with invalid integer")
				continue
			}
			if !yield(key, float64(v)) {
				return
			}
		}
	}
}
