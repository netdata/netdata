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

type metricGroup struct {
	name string
	// needs, when set, reports whether the earlier queries of this poll gave the
	// observations this query's rows depend on; the query is skipped otherwise.
	needs func() bool
	query string
	read  func([]map[string]any) bool
}

// poll opens one session, identifies the host for a generated node, queries
// every metric group and, when due, refreshes the host inventory in the same
// session. It fails when the host is not the one the node belongs to, or when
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

	var snapshot observations
	// The fixed-drive rows also feed the inventory's disk capacity label. A disk
	// query without an answer keeps the label's previous value.
	var fixedDrives []map[string]any
	var fixedDrivesRead bool
	// timing is the poller's clock around the query whose rows are being read.
	var timing queryTiming
	groups := [...]metricGroup{
		{name: "CPU", query: queryCPU, read: snapshot.readCPU},
		{name: "memory", query: queryMemory, read: snapshot.readMemory},
		{
			name:  "memory counters",
			query: queryMemoryCounters,
			read:  snapshot.readMemoryCounters,
		},
		{
			name:  "paging file",
			query: queryPagingFiles,
			read:  snapshot.readPagingFiles,
		},
		{
			name:  "NUMA node",
			query: queryNUMANodes,
			read:  snapshot.readNUMANodes,
		},
		{
			name:  "system",
			query: querySystem,
			read:  func(rows []map[string]any) bool { return snapshot.readSystem(rows, timing) },
		},
		{
			name:  "terminal services",
			query: queryTerminalServices,
			read:  snapshot.readTerminalServices,
		},
		{
			name:  "time service",
			query: queryTimeService,
			read:  snapshot.readTimeService,
		},
		{
			name:  "network",
			query: queryNetworkInterfaces,
			read:  snapshot.readNetworkInterfaces,
		},
		{
			name: "network adapter",
			// Adapters are virtual only when this poll's interface list lacks
			// them; a host reached over the network lists at least one interface.
			needs: func() bool { return len(snapshot.physicalInterfaces) > 0 },
			query: queryNetworkAdapters,
			read:  snapshot.readNetworkAdapters,
		},
		{name: "TCPv4", query: queryTCPv4, read: snapshot.readTCP(ipv4)},
		{name: "TCPv6", query: queryTCPv6, read: snapshot.readTCP(ipv6)},
		{name: "UDPv4", query: queryUDPv4, read: snapshot.readUDP(ipv4)},
		{name: "UDPv6", query: queryUDPv6, read: snapshot.readUDP(ipv6)},
		{
			name:  "disk",
			query: queryDisk,
			read: func(rows []map[string]any) bool {
				fixedDrives, fixedDrivesRead = rows, true
				return snapshot.readDisks(rows)
			},
		},
		{
			name:  "physical disk",
			query: queryPhysicalDisks,
			read:  snapshot.readPhysicalDisks,
		},
		{
			name:  "SMB server",
			query: querySMBServer,
			read:  snapshot.readSMBServer,
		},
		{
			name:  "SMB share",
			query: querySMBShares,
			read:  snapshot.readSMBShares,
		},
	}

	// sessionLost: the session failed, so later queries and the inventory would
	// fail the same way.
	var succeeded, sessionLost bool
	var failures [len(groups)]error
	var missingClass [len(groups)]bool
	for i, group := range groups {
		if group.needs != nil && !group.needs() {
			continue
		}
		if time.Now().Before(c.pausedUntil[group.name]) {
			continue
		}
		if ctx.Err() != nil {
			return observations{}, c.interrupted(parent, ctx)
		}
		sent := c.queryClock()
		rows, err := session.Query(ctx, group.query)
		timing = queryTiming{
			sent:     sent,
			duration: c.queryClock().Sub(sent),
		}
		failed := wmiquery.SessionFailed(err)
		if failed && !reached && ctx.Err() == nil {
			// WinRM connects and logs in with the first query.
			return observations{}, safeTransportError("failed to open WMI session", err)
		}
		reached = reached || !failed
		sessionLost = sessionLost || failed
		switch {
		case err != nil:
			failures[i] = safeTransportError(group.name+" WMI query failed", err)
			missingClass[i] = wmiquery.MissingClass(err)
		case !group.read(rows):
			failures[i] = publicError(group.name + " WMI query returned no usable observations")
		default:
			succeeded = true
		}
	}

	if ctx.Err() != nil {
		return observations{}, c.interrupted(parent, ctx)
	}
	if !succeeded {
		var messages []string
		for _, failure := range failures {
			if message, ok := dyncfg.PublicMessage(failure); ok {
				messages = append(messages, message)
			}
		}
		summary := "no WMI query group succeeded: " + strings.Join(messages, "\n")
		return observations{}, dyncfg.NewPublicError(summary, errors.Join(failures[:]...))
	}
	for i, err := range failures {
		switch {
		case err == nil:
		case missingClass[i]:
			// The host does not have the group's class: the pause, not the
			// logger's limit, keeps this to one warning per check.
			c.pauseGroup(groups[i].name)
			c.Warning(err)
		default:
			c.Limit("wmi:"+groups[i].name, 1, time.Hour).Warning(err)
		}
	}
	// Check's poll primes the CPU sample, so the first collection already has
	// an interval. A failed CPU query keeps the previous sample, so the next
	// interval spans both.
	snapshot.cpu = cpuUtilizationBetween(c.lastCPU, snapshot.cpuTimes)
	if !snapshot.cpuTimes.empty() {
		c.lastCPU = snapshot.cpuTimes
	}
	if snapshot.physicalDisksRead {
		// Like the native Windows Agent, read a disk's model and device ID
		// once, when it first appears.
		if !sessionLost && snapshot.unknownDiskDrive(c.diskDrives) {
			sessionLost = c.lookupDiskDrives(ctx, session, &snapshot)
		}
		c.updatePhysicalDisks(previousDisks, snapshot.physicalDisks)
	}
	if inventoryDue && !sessionLost {
		c.refreshInventory(ctx, session, fixedDrives, fixedDrivesRead)
	}
	// Exhausting the optional inventory budget must not discard successful samples.
	return snapshot, parent.Err()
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
