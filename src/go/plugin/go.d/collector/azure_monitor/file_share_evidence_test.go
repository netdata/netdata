// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/require"
)

func TestFileShareDefaultSliceTimeoutBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reads int
		var window time.Duration
		var logs bytes.Buffer
		c := newFileShareScheduleCollector(t, &start, func(req *http.Request) (*http.Response, error) {
			reads++
			if reads == 1 {
				deadline, _ := req.Context().Deadline()
				window = time.Until(deadline)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		})
		c.now = time.Now
		c.UpdateEvery = defaultUpdateEvery
		c.Timeout = defaultTimeout
		c.Logger = logger.NewWithWriter(&logs)

		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share inventory unavailable")
		require.Equal(t, 1, reads)
		require.Equal(t, 15*time.Second, window, "the default Files window, not the 30-second request timeout, bounds the read")
		require.Contains(t, logs.String(), "operation=list")
		require.Contains(t, logs.String(), "class=timeout local Files read deadline reached")

		time.Sleep(time.Until(start.Add(4 * time.Minute)))
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share inventory unavailable")
		require.Equal(t, 1, reads, "failure stays visible during backoff without another wire request")

		time.Sleep(time.Until(start.Add(6 * time.Minute)))
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))
		require.Equal(t, 2, reads, "a transient timeout permits retry after five minutes")
		require.Empty(t, fileShareCapacitySamples(c), "authoritative empty inventory has no synthetic sample")
	})
}

func TestFileShareDeferralPreservesEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		now := start
		var reads int
		var logs bytes.Buffer
		c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
			reads++
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		})
		c.Logger = logger.NewWithWriter(&logs)

		deferCollection := func() error {
			ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
			defer cancel()
			return collectFileShareCycle(t, c, ctx)
		}

		require.NoError(t, deferCollection(), "before the first attempt there is no outage evidence")
		require.Zero(t, reads)
		require.NotContains(t, logs.String(), "capacity read failed")
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))
		require.Equal(t, 1, reads)

		now = start.Add(59 * time.Minute)
		require.NoError(t, collectFileShareCycle(t, c, t.Context()), "fresh empty inventory is useful between polls")
		require.Equal(t, 1, reads)

		now = start.Add(time.Hour)
		require.ErrorContains(t, deferCollection(), "file share inventory unavailable")
		require.Equal(t, 1, reads, "an expired empty inventory is no longer evidence")
		require.NotContains(t, logs.String(), "capacity read failed", "no additional read was attempted")
		require.NoError(t, collectFileShareCycle(t, c, t.Context()), "deferral adds no retry delay")
		require.Equal(t, 2, reads)
	})
}

func TestFileShareCallerCancellationDoesNotCertifyInventory(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reads int
	var logs bytes.Buffer
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		reads++
		if reads == 1 {
			cancel()
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"late-share"}]}`))
		}
		require.Empty(t, req.URL.Query().Get("$expand"), "a canceled list cannot enqueue stats")
		return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
	})
	c.Logger = logger.NewWithWriter(&logs)

	require.ErrorIs(t, collectFileShareCycle(t, c, ctx), context.Canceled)
	require.Equal(t, 1, reads)
	require.NotContains(t, logs.String(), "capacity read failed")
	require.NoError(t, collectFileShareCycle(t, c, t.Context()), "caller cancellation adds no retry delay")
	require.Equal(t, 2, reads)
	require.Empty(t, fileShareCapacitySamples(c))
}

func TestFileShareStatsDeadlineDoesNotCertifyLateValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		now := start
		var lists, stats int
		c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("$expand") != "stats" {
				lists++
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
			}
			stats++
			if stats == 1 {
				<-req.Context().Done()
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":7}}`))
		})
		c.Timeout = confopt.Duration(250 * time.Millisecond)

		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share capacity unavailable")
		require.Empty(t, fileShareCapacitySamples(c), "a failed poll publishes nothing")

		now = start.Add(4 * time.Minute)
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share capacity unavailable")
		require.Equal(t, 1, stats)

		now = start.Add(5 * time.Minute)
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))
		require.Equal(t, map[string]metrix.SampleValue{"reports": gibibyte - 7}, fileShareCapacitySamples(c))
		require.Equal(t, 1, lists)
		require.Equal(t, 2, stats)
	})
}

func TestFileShareReadsNeedMinimumWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var logs bytes.Buffer
		c := newFileShareScheduleCollector(t, &start, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("$expand") != "stats" {
				shares := make([]map[string]string, 40)
				for i := range shares {
					shares[i] = map[string]string{"name": fmt.Sprintf("share-%02d", i)}
				}
				return azureTestResponse(req, http.StatusOK, map[string]any{"value": shares})
			}
			// Healthy but slow.
			time.Sleep(700 * time.Millisecond)
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
		})
		c.now = time.Now
		c.UpdateEvery = defaultUpdateEvery
		c.Timeout = defaultTimeout
		c.Logger = logger.NewWithWriter(&logs)

		// A read starts while 5 of the window's 15 seconds are left: 15 reads of 700 ms.
		for poll := range 2 {
			require.NoError(t, collectFileShareCycle(t, c, t.Context()))
			var valid, failed int
			for _, account := range c.fileShares.accounts {
				for _, share := range account.shares {
					switch {
					case time.Now().Before(share.validUntil):
						valid++
					case share.attempted:
						failed++
					}
				}
			}
			require.Zero(t, failed, "poll %d: a read without enough window left stays queued", poll)
			require.Equal(t, 15*(poll+1), valid, "poll %d: queued reads continue", poll)
			require.NotContains(t, logs.String(), "class=timeout")
			time.Sleep(time.Until(start.Add(time.Duration(poll+1) * time.Minute)))
		}
	})
}

func TestFileShareRefreshesValueExpiringDuringPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var lists, stats int
		c := newFileShareScheduleCollector(t, &start, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("$expand") != "stats" {
				lists++
				time.Sleep(400 * time.Millisecond)
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
			}
			stats++
			time.Sleep(300 * time.Millisecond)
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":7}}`))
		})
		c.now = time.Now
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))

		// The list is due again. The share value is still valid for 200 ms and
		// expires while the list request is in flight.
		time.Sleep(time.Until(start.Add(time.Hour + 500*time.Millisecond)))
		require.NoError(t, collectFileShareCycle(t, c, t.Context()), "every request succeeded and the window was open")
		require.Equal(t, 2, lists)
		require.Equal(t, 2, stats)
		require.Equal(t, map[string]metrix.SampleValue{"reports": gibibyte - 7}, fileShareCapacitySamples(c))
	})
}

func TestFileShareRetryWaitsForItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var stats int
		c := newFileShareScheduleCollector(t, &start, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("$expand") != "stats" {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
			}
			stats++
			time.Sleep(2 * time.Second)
			if stats == 1 {
				return azureTestResponse(req, http.StatusServiceUnavailable, nil)
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":7}}`))
		})
		c.now = time.Now
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share capacity unavailable")
		require.Equal(t, 1, stats)

		// The retry is due two seconds after this poll starts.
		time.Sleep(time.Until(start.Add(5 * time.Minute)))
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share capacity unavailable")
		require.Equal(t, 1, stats, "a retry is not sent ahead of its deadline")

		time.Sleep(time.Until(start.Add(6 * time.Minute)))
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))
		require.Equal(t, 2, stats)
	})
}

func TestFileShareFailedEarlyRefreshKeepsValidEvidence(t *testing.T) {
	tests := map[string]struct {
		inventory string
	}{
		"empty inventory": {inventory: `{"value":[]}`},
		"share value":     {inventory: `{"value":[{"name":"reports"}]}`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				failing := false
				c := newFileShareScheduleCollector(t, &start, func(req *http.Request) (*http.Response, error) {
					if failing {
						return azureTestResponse(req, http.StatusInternalServerError, nil)
					}
					if req.URL.Query().Get("$expand") == "stats" {
						return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":7}}`))
					}
					return azureTestResponse(req, http.StatusOK, json.RawMessage(tc.inventory))
				})
				c.now = time.Now
				require.NoError(t, collectFileShareCycle(t, c, t.Context()))
				published := fileShareCapacitySamples(c)

				// The hourly refresh starts ten seconds before the result expires, and fails.
				failing = true
				time.Sleep(time.Until(start.Add(time.Hour - 10*time.Second)))
				require.NoError(t, collectFileShareCycle(t, c, t.Context()), "the earlier result is valid for ten more seconds")
				require.Equal(t, published, fileShareCapacitySamples(c))

				time.Sleep(time.Until(start.Add(time.Hour + time.Minute)))
				require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share inventory unavailable")
			})
		})
	}
}
