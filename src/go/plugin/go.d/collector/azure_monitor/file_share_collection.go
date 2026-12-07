// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/azure_monitor/azureprofiles"
)

const fileShareReadsPerPoll = 32

type fileShareCollection struct {
	profiles []string
	// Azure reads are shared by account. Publication follows each profile membership.
	accounts map[string]*fileShareAccount
	bindings map[resourceIdentity]*fileShareBinding
}

type fileShareBinding struct {
	account     *fileShareAccount
	parentMeter metrix.SnapshotMeter
	meter       metrix.SnapshotMeter
	profile     string
	gauges      map[string]fileShareGauges
}

type fileShareGauges struct {
	free     metrix.SnapshotMeasureSetGauge
	capacity metrix.SnapshotMeasureSetGauge
}

type fileShareAccount struct {
	info            resourceInfo
	shares          map[string]*fileShareSample
	listDue         time.Time
	listCompletedAt time.Time
	listFailed      bool // A failed acquisition remains visible until the next complete list.
	// Only a complete list can retire shares. Keep partial inventory across poll budgets.
	nextLink string
	listed   map[string]bool
	links    map[string]bool
}

type fileShareSample struct {
	capacity   fileShareCapacity
	nextRead   time.Time
	validUntil time.Time
	attempted  bool
}

type fileShareRead struct {
	account *fileShareAccount
	name    string // Empty for an inventory page.
	due     time.Time
}

// Useful means current capacity or a current empty inventory. An error without
// it reports failed acquisition.
type fileShareCollectResult struct {
	useful bool
	err    error
}

func newFileShareCollection(profiles []*profileRuntime) *fileShareCollection {
	var names []string
	for _, profile := range profiles {
		if profile.Reader == azureprofiles.ReaderAzureFileShares {
			names = append(names, profile.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return &fileShareCollection{profiles: names}
}

func (s *fileShareCollection) reconcile(c *Collector) {
	accounts := make(map[string]*fileShareAccount, len(s.accounts))
	bindings := make(map[resourceIdentity]*fileShareBinding, len(s.bindings))
	allowed := normalizedFilterSet(c.SubscriptionIDs)
	for _, profile := range s.profiles {
		for _, info := range c.discovery.ByProfile[profile] {
			if _, ok := allowed[stringsLowerTrim(info.SubscriptionID)]; !ok {
				continue
			}
			account := accounts[info.idKey]
			if account == nil {
				account = s.accounts[info.idKey]
				if account == nil {
					account = &fileShareAccount{shares: make(map[string]*fileShareSample), listDue: c.now()}
				}
				account.info = info
				accounts[info.idKey] = account
			}

			id := resourceIdentityFor(info, profile)
			parent := c.observations.resources[id]
			binding := s.bindings[id]
			if binding == nil || binding.parentMeter != parent.meter {
				// Share identity and the flattened measure field own these labels.
				labels := maps.Clone(parent.labels)
				delete(labels, "file_share")
				delete(labels, metrix.MeasureSetFieldLabel)
				binding = &fileShareBinding{
					account:     account,
					parentMeter: parent.meter,
					meter:       resourceMeter(c.observations.meter, info.HostScope, labels),
					profile:     profile,
					gauges:      make(map[string]fileShareGauges),
				}
			}
			bindings[id] = binding
		}
	}
	s.accounts, s.bindings = accounts, bindings
}

func (c *Collector) collectFileShares(ctx context.Context, pollDeadline time.Time) fileShareCollectResult {
	s := c.fileShares
	now := c.now()
	// Ordinary Metrics work has already run. Leave time for publication even if Storage stalls.
	budget := secondsToDuration(c.UpdateEvery) / 4
	// A scheduled refresh that falls due before this poll's reads can end is due
	// now. Otherwise a value could expire behind a slower read and miss its
	// refresh. A retry waits for its own deadline.
	horizon := now.Add(budget)
	var due []fileShareRead
	for _, a := range s.accounts {
		listDue := !now.Before(a.listDue) || (!a.listFailed && !horizon.Before(a.listDue))
		if listDue && c.management.fileShareHold(a.info, "", now).until.IsZero() {
			due = append(due, fileShareRead{
				account: a,
				due:     a.listDue,
			})
		}
		for name, sample := range a.shares {
			refresh := sample.nextRead.Equal(sample.validUntil)
			if !now.Before(sample.nextRead) || (refresh && !horizon.Before(sample.nextRead)) {
				due = append(due, fileShareRead{
					account: a,
					name:    name,
					due:     sample.nextRead,
				})
			}
		}
	}
	if len(due) > 0 {
		if deadline, ok := ctx.Deadline(); ok {
			pollDeadline = earliestDeadline(pollDeadline, deadline.Add(-min(budget, time.Second)))
		}
		deadline := earliestDeadline(pollDeadline, time.Now().Add(budget))
		// A read gets a fair share of the window, or its full request timeout,
		// before a missed deadline can count against Azure.
		minAttempt := budget / 3
		if timeout := c.Timeout.Duration(); timeout > 0 && timeout < minAttempt {
			minAttempt = timeout
		}
		budgetCtx, cancel := context.WithDeadline(ctx, deadline)
		c.readDueFileShares(ctx, budgetCtx, due, minAttempt)
		cancel()
	}
	if err := ctx.Err(); err != nil {
		return fileShareCollectResult{err: err}
	}

	// Inventory owns presence: every known share is written, as a value or a gap.
	var result fileShareCollectResult
	now = c.now()
	var inventoryUnavailable, capacityUnavailable bool
	for _, account := range s.accounts {
		empty := len(account.shares) == 0 && !account.listCompletedAt.IsZero()
		switch {
		case empty && now.Before(account.listCompletedAt.Add(time.Hour)):
			// A failed refresh does not end the earlier result's validity.
			result.useful = true
		case empty, account.listFailed:
			inventoryUnavailable = true
		}
	}
	free := metrix.MeasureSetPoint{Values: make([]float64, 1)}
	capacity := metrix.MeasureSetPoint{Values: make([]float64, 2)}
	for _, binding := range s.bindings {
		available, unavailable := binding.publish(now, free, capacity)
		result.useful = result.useful || available
		capacityUnavailable = capacityUnavailable || unavailable
	}
	if !result.useful {
		switch {
		case inventoryUnavailable:
			result.err = errors.New("Azure file share inventory unavailable")
		case capacityUnavailable:
			result.err = errors.New("Azure file share capacity unavailable")
		}
	}
	return result
}

func (b *fileShareBinding) publish(now time.Time, free, capacity metrix.MeasureSetPoint) (available, unavailable bool) {
	for name := range b.gauges {
		if b.account.shares[name] == nil {
			delete(b.gauges, name)
		}
	}
	for name, sample := range b.account.shares {
		gauges, ok := b.gauges[name]
		if !ok {
			meter := b.meter.WithLabels(metrix.Label{Key: "file_share", Value: name})
			gauges.free = meter.MeasureSetGauge(azureprofiles.FileShareCapacityInstrument(b.profile),
				metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "bytes"}))
			gauges.capacity = meter.MeasureSetGauge(azureprofiles.FileShareUsageInstrument(b.profile),
				metrix.WithMeasureSetFields(
					// ARM int64 usage can round above MaxInt64 in the metric store.
					metrix.MeasureFieldSpec{Name: "used_bytes", Float: true},
					metrix.MeasureFieldSpec{Name: "quota_bytes"},
				))
			b.gauges[name] = gauges
		}
		// Inventory owns chart lifetime. Expired values produce a gap.
		if now.Before(sample.validUntil) {
			free.Values[0] = float64(sample.capacity.freeBytes())
			capacity.Values[0] = float64(sample.capacity.usedBytes)
			capacity.Values[1] = float64(sample.capacity.quotaBytes)
			available = true
		} else {
			free.Values[0] = math.NaN()
			capacity.Values[0], capacity.Values[1] = math.NaN(), math.NaN()
			unavailable = unavailable || sample.attempted
		}
		gauges.free.ObservePoint(free)
		gauges.capacity.ObservePoint(capacity)
	}
	return available, unavailable
}

func (c *Collector) readDueFileShares(ctx, budgetCtx context.Context, due []fileShareRead, minAttempt time.Duration) {
	slices.SortFunc(due, func(a, b fileShareRead) int {
		return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.account.info.idKey, b.account.info.idKey), cmp.Compare(a.name, b.name))
	})
	windowEnd, _ := budgetCtx.Deadline()
	reads, held, skipped := 0, 0, 0
	for i := 0; i < len(due) && reads < fileShareReadsPerPoll && budgetCtx.Err() == nil; i++ {
		op := due[i]
		a := op.account
		sample := a.shares[op.name]
		if op.name != "" && sample == nil {
			skipped++
			continue
		}
		if hold := c.management.fileShareHold(a.info, op.name, c.now()); !hold.until.IsZero() {
			held++
			continue
		}
		started := time.Now()
		if windowEnd.Sub(started) < minAttempt {
			// The remaining reads stay queued for the next poll.
			break
		}
		readCtx, cancel := withOptionalTimeout(budgetCtx, c.Timeout.Duration())
		deadline, _ := readCtx.Deadline()
		var (
			names []string
			next  string
			stats fileShareCapacity
			err   error
		)
		if op.name == "" {
			names, next, err = c.management.listFileShares(readCtx, a.info, a.nextLink)
		} else {
			stats, err = c.management.fileShareStats(readCtx, a.info, op.name)
		}
		finished := time.Now()
		deadlineReached := readCtx.Err() == context.DeadlineExceeded || !finished.Before(deadline)
		cancel()
		var hold *armReadHold
		if errors.As(err, &hold) {
			held++
			continue
		}
		reads++
		if ctx.Err() != nil {
			// Caller cancellation is not Storage evidence or a retry delay.
			break
		}
		received := c.now()
		throttled := armThrottled(err)
		localTimeout := deadlineReached && !throttled
		if localTimeout {
			err = context.DeadlineExceeded
		}
		operation := "list"
		if sample == nil {
			if err == nil {
				due, err = a.applyPage(names, next, received, due)
			}
			if err != nil {
				a.listFailed = true
			}
		} else {
			operation = "stats"
			sample.attempted = true
			if err == nil {
				sample.capacity = stats
				sample.validUntil = received.Add(time.Hour)
				sample.nextRead = sample.validUntil
			}
		}
		if err == nil {
			continue
		}
		if throttled {
			// Shared ARM admission owns the hold. Move this operation behind older work.
			a.scheduleRead(op.name, received)
		} else {
			a.readFailed(op.name, err, received)
		}
		class, detail := batchFailureReason(err)
		if localTimeout {
			detail = fmt.Sprintf("local Files read deadline reached (budget=%s elapsed=%s)",
				deadline.Sub(started).Round(time.Millisecond), finished.Sub(started).Round(time.Millisecond))
		}
		c.Limit("file-share:"+operation+":"+class, 1, time.Hour).
			Warningf("Azure Files capacity read failed: operation=%s account=%s share=%q class=%s %s",
				operation, a.info.diagnosticName(), op.name, class, detail)
	}
	c.Debugf("Azure Files capacity: %d ARM reads this poll, %d held, %d deferred", reads, held, len(due)-reads-held-skipped)
}

func (a *fileShareAccount) applyPage(names []string, next string, now time.Time, due []fileShareRead) ([]fileShareRead, error) {
	if a.listed == nil {
		a.listed = make(map[string]bool, len(names))
		a.links = make(map[string]bool)
	}
	for _, name := range names {
		a.listed[name] = true
	}
	if next != "" {
		if a.links[next] {
			return due, errors.New("repeated Azure file share continuation link")
		}
		a.links[next] = true
		a.nextLink = next
		// Queue the next page behind other due work, including across poll boundaries.
		a.listDue = now
		return append(due, fileShareRead{
			account: a,
			due:     now,
		}), nil
	}
	for name := range a.shares {
		if !a.listed[name] {
			delete(a.shares, name)
		}
	}
	for name := range a.listed {
		if a.shares[name] == nil {
			a.shares[name] = &fileShareSample{
				nextRead: now,
			}
			due = append(due, fileShareRead{
				account: a,
				name:    name,
				due:     now,
			})
		}
	}
	a.listed, a.links, a.nextLink = nil, nil, ""
	a.listCompletedAt = now
	a.listFailed = false
	a.listDue = now.Add(time.Hour)
	return due, nil
}

func (a *fileShareAccount) readFailed(name string, err error, now time.Time) {
	retry := now.Add(5 * time.Minute)
	var response *azcore.ResponseError
	if errors.As(err, &response) {
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			retry = now.Add(time.Hour)
		case http.StatusNotFound:
			// Storage can return 404 when a subscription is temporarily unready.
			// Only a complete enumeration establishes that a share was removed.
			if name == "" && !strings.EqualFold(response.ErrorCode, "SubscriptionStateForbidden") {
				retry = now.Add(time.Hour)
			}
		}
		if response.RawResponse != nil {
			if until := retryAfterTime(response.RawResponse.Header, now); until.After(retry) {
				retry = until
			}
		}
	}
	if name == "" && !errors.Is(err, context.DeadlineExceeded) {
		a.listed, a.links, a.nextLink = nil, nil, ""
	}
	a.scheduleRead(name, retry)
}

func (a *fileShareAccount) scheduleRead(name string, next time.Time) {
	if name == "" {
		a.listDue = next
	} else {
		a.shares[name].nextRead = next
	}
}
