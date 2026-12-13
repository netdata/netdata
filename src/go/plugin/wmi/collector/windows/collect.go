// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/wmi/collector/windows/internal/wmiquery"
)

// metricGroup is one query of a poll and how to read its rows. Its name
// identifies the group in diagnostics.
type metricGroup struct {
	name string
	// needs, when set, reports whether the earlier queries of this poll gave the
	// observations this query's rows depend on; the query is skipped otherwise.
	needs func() bool
	query string
	read  func([]map[string]any) bool
}

// pollState is one poll's observations and what its queries leave for later
// queries and for the inventory.
type pollState struct {
	snapshot observations
	// timing is the poller's clock around the query whose rows are being read.
	timing queryTiming
	// The fixed-drive rows also feed the inventory's disk capacity label. A disk
	// query without an answer keeps the label's previous value.
	fixedDrives     []map[string]any
	fixedDrivesRead bool
}

// metricGroups lists the poll's queries, in the order they are sent, and how
// each reads its rows into p.
func (p *pollState) metricGroups() []metricGroup {
	o := &p.snapshot
	return []metricGroup{
		{name: "CPU", query: queryCPU, read: o.readCPU},
		{name: "memory", query: queryMemory, read: o.readMemory},
		{name: "memory counters", query: queryMemoryCounters, read: o.readMemoryCounters},
		{name: "paging file", query: queryPagingFiles, read: o.readPagingFiles},
		{name: "NUMA node", query: queryNUMANodes, read: o.readNUMANodes},
		{
			name:  "system",
			query: querySystem,
			read:  func(rows []map[string]any) bool { return o.readSystem(rows, p.timing) },
		},
		{name: "terminal services", query: queryTerminalServices, read: o.readTerminalServices},
		{name: "time service", query: queryTimeService, read: o.readTimeService},
		{name: "network", query: queryNetworkInterfaces, read: o.readNetworkInterfaces},
		{
			name: "network adapter",
			// Adapters are virtual only when this poll's interface list lacks
			// them; a host reached over the network lists at least one interface.
			needs: func() bool { return len(o.physicalInterfaces) > 0 },
			query: queryNetworkAdapters,
			read:  o.readNetworkAdapters,
		},
		{name: "TCPv4", query: queryTCPv4, read: o.readTCP(ipv4)},
		{name: "TCPv6", query: queryTCPv6, read: o.readTCP(ipv6)},
		{name: "UDPv4", query: queryUDPv4, read: o.readUDP(ipv4)},
		{name: "UDPv6", query: queryUDPv6, read: o.readUDP(ipv6)},
		{
			name:  "disk",
			query: queryDisk,
			read: func(rows []map[string]any) bool {
				p.fixedDrives, p.fixedDrivesRead = rows, true
				return o.readDisks(rows)
			},
		},
		{name: "physical disk", query: queryPhysicalDisks, read: o.readPhysicalDisks},
		{name: "SMB server", query: querySMBServer, read: o.readSMBServer},
		{name: "SMB share", query: querySMBShares, read: o.readSMBShares},
	}
}

// poll opens one session, identifies the host for a generated node, queries
// the metric groups that are due and, when due, refreshes the host inventory in
// the same session. It fails when the host is not the one the node belongs to, or when
// no group produced observations; failed groups are logged and leave gaps.
func (c *Collector) poll(parent context.Context, inventoryDue bool) (observations, error) {
	ctx, cancel := context.WithTimeout(parent, c.Timeout.Duration())
	defer cancel()

	// Disk intervals span consecutive polls only: across a failed poll, a
	// 32-bit operation count could wrap unnoticed.
	previousDisks := c.lastDisks
	c.lastDisks = nil

	session, err := c.newSession(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return observations{}, c.interrupted(parent, ctx)
		}
		return observations{}, safeTransportError("failed to open WMI session", err)
	}
	defer session.Close()

	// reached: a query got an answer from the host.
	var reached bool
	if c.Vnode == "" {
		if reached, err = c.identify(parent, ctx, session); err != nil {
			return observations{}, err
		}
	}

	var p pollState
	groups := p.metricGroups()
	results, err := c.queryGroups(parent, ctx, session, &p, groups, reached)
	if err != nil {
		return observations{}, err
	}
	c.logAndPauseFailedGroups(groups, results)
	c.updateCPU(&p.snapshot)
	sessionLost := results.sessionLost
	if p.snapshot.physicalDisksRead {
		// Like the native Windows Agent, read a disk's model and device ID
		// once, when it first appears.
		if !sessionLost && p.snapshot.unknownDiskDrive(c.diskDrives) {
			sessionLost = c.lookupDiskDrives(ctx, session, &p.snapshot)
		}
		c.updatePhysicalDisks(previousDisks, p.snapshot.physicalDisks)
	}
	if inventoryDue && !sessionLost {
		c.refreshInventory(ctx, session, p.fixedDrives, p.fixedDrivesRead)
	}
	// Exhausting the optional inventory budget must not discard successful samples.
	return p.snapshot, parent.Err()
}

// groupResults is what a poll's queries left: each group's failure, whether
// it failed because the host does not have its class, and whether the session
// failed, so later queries and the inventory would fail the same way.
type groupResults struct {
	failures     []error
	missingClass []bool
	sessionLost  bool
}

// queryGroups sends every query of the poll that is due and reads its rows into
// p. It fails when the poll runs out of time, when the session never reaches
// the host, or when no group produces observations.
func (c *Collector) queryGroups(
	parent, ctx context.Context,
	session querySession,
	p *pollState,
	groups []metricGroup,
	reached bool,
) (groupResults, error) {
	results := groupResults{
		failures:     make([]error, len(groups)),
		missingClass: make([]bool, len(groups)),
	}
	var succeeded bool
	for i, group := range groups {
		if group.needs != nil && !group.needs() {
			continue
		}
		if time.Now().Before(c.pausedUntil[group.name]) {
			continue
		}
		if ctx.Err() != nil {
			return groupResults{}, c.interrupted(parent, ctx)
		}
		sent := c.queryClock()
		rows, err := session.Query(ctx, group.query)
		p.timing = queryTiming{
			sent:     sent,
			duration: c.queryClock().Sub(sent),
		}
		failed := wmiquery.SessionFailed(err)
		if failed && !reached && ctx.Err() == nil {
			// WinRM connects and logs in with the first query.
			return groupResults{}, safeTransportError("failed to open WMI session", err)
		}
		reached = reached || !failed
		results.sessionLost = results.sessionLost || failed
		switch {
		case err != nil:
			results.failures[i] = safeTransportError(group.name+" WMI query failed", err)
			results.missingClass[i] = wmiquery.MissingClass(err)
		case !group.read(rows):
			results.failures[i] = publicError(group.name + " WMI query returned no usable observations")
		default:
			succeeded = true
		}
	}

	if ctx.Err() != nil {
		return groupResults{}, c.interrupted(parent, ctx)
	}
	if !succeeded {
		return groupResults{}, noGroupSucceeded(results.failures)
	}
	return results, nil
}

// noGroupSucceeded fails a poll with every group's public failure message.
func noGroupSucceeded(failures []error) error {
	var messages []string
	for _, failure := range failures {
		if message, ok := dyncfg.PublicMessage(failure); ok {
			messages = append(messages, message)
		}
	}
	summary := "no WMI query group succeeded: " + strings.Join(messages, "\n")
	return dyncfg.NewPublicError(summary, errors.Join(failures...))
}

// logAndPauseFailedGroups logs the failed groups of a poll that succeeded and
// pauses the groups whose class the host does not have.
func (c *Collector) logAndPauseFailedGroups(groups []metricGroup, results groupResults) {
	for i, err := range results.failures {
		switch {
		case err == nil:
		case results.missingClass[i]:
			// The host does not have the group's class: the pause, not the
			// logger's limit, keeps this to one warning per check.
			c.pauseGroup(groups[i].name)
			c.Warning(err)
		default:
			c.Limit("wmi:"+groups[i].name, 1, time.Hour).Warning(err)
		}
	}
}

// updateCPU computes the processor shares of the interval since the previous
// CPU sample and keeps this poll's sample for the next one. Check's poll primes
// the sample, so the first collection already has an interval. A failed CPU
// query keeps the previous sample, so the next interval spans both.
func (c *Collector) updateCPU(snapshot *observations) {
	snapshot.cpu = cpuUtilizationBetween(c.lastCPU, snapshot.cpuTimes)
	if !snapshot.cpuTimes.empty() {
		c.lastCPU = snapshot.cpuTimes
	}
}

// missingClassPause is how long a metric group whose WMI class the host does
// not have goes unqueried. The class can appear later, for example after an
// upgrade of the host, without the job restarting.
const missingClassPause = time.Hour

// pauseGroup stops querying a metric group until missingClassPause has passed.
// A poll in which no group succeeded pauses nothing, so a host that answered
// nothing usable is queried in full again.
func (c *Collector) pauseGroup(name string) {
	if c.pausedUntil == nil {
		c.pausedUntil = make(map[string]time.Time)
	}
	c.pausedUntil[name] = time.Now().Add(missingClassPause)
}

// withOptionalBudget bounds an optional lookup within the poll, such as the
// inventory, by its own budget and by half of the poll's remaining time, which
// leaves room for the lookups after it and for closing the session.
func withOptionalBudget(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	deadline, _ := ctx.Deadline()
	return context.WithTimeout(ctx, min(budget, time.Until(deadline)/2))
}

// interrupted explains why the poll context ended: an expired collection
// timeout, or the job's own cancellation.
func (c *Collector) interrupted(parent, ctx context.Context) error {
	if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The timeout is a configuration value, so only the wrapping text names it.
		expired := dyncfg.NewPublicError("WMI collection did not finish within the timeout", ctx.Err())
		return fmt.Errorf("%w of %s", expired, c.Timeout.Duration())
	}
	return ctx.Err()
}
