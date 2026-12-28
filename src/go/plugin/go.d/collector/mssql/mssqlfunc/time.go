// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// requestedTimeRange returns the timeframe of a request. Without before it ends now, and without after it is as long
// as defaultRange.
func requestedTimeRange(
	params funcapi.RawParams,
	now time.Time,
	defaultRange time.Duration,
) (after, before time.Time, err error) {
	requestedAfter, requestedBefore, err := params.TimeRange(now)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	before = now
	if requestedBefore != nil {
		before = time.Unix(*requestedBefore, 0)
	}
	after = before.Add(-defaultRange)
	if requestedAfter != nil {
		after = time.Unix(*requestedAfter, 0)
	}
	if after.After(before) {
		return time.Time{}, time.Time{}, errors.New("after must not be in the future")
	}
	return after, before, nil
}

// recordedTimeRange returns the timeframe of a request that lists events. A zero time means no limit.
func recordedTimeRange(params funcapi.RawParams, now time.Time) (after, before time.Time, err error) {
	after, before, err = requestedTimeRange(params, now, 0)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if !params.Has(funcapi.ParamAfter) {
		after = time.Time{}
	}
	// Only an omitted or zero bound means through now. A continuation can name this second or a
	// later one when the SQL Server clock is ahead. Keep that explicit bound exclusive.
	raw, _ := params.Text(funcapi.ParamBefore) // requestedTimeRange already validated the integer
	if raw == "" || raw == "0" {
		before = time.Time{}
	}
	return after, before, nil
}

// halfOfTimeLeft bounds additional work, so that it cannot cost the request what it already has.
func halfOfTimeLeft(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, limit)
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func milliseconds(n int64) time.Duration { return time.Duration(n) * time.Millisecond }
