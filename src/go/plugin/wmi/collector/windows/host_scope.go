// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/netdata/netdata/go/plugins/plugin/wmi/collector/windows/internal/wmiquery"
)

const querySystemUUID = "SELECT UUID FROM Win32_ComputerSystemProduct"

// placeholderUUIDs stand in for a unique system UUID: all zeros, which Windows
// reports when the firmware has none, all F's, and a common firmware default,
// in Windows' byte order and in the order of tools that do not swap its first
// three fields.
var placeholderUUIDs = [...]uuid.UUID{
	uuid.Nil,
	uuid.Max,
	uuid.MustParse("03000200-0400-0500-0006-000700080009"),
	uuid.MustParse("00020003-0004-0005-0006-000700080009"),
}

// parseSystemUUID returns the host's SMBIOS system UUID in lowercase canonical
// form, or "" when the reply holds none that identifies the machine: the value
// is missing, is not a UUID, or is a placeholder.
func parseSystemUUID(row map[string]any) string {
	id, err := uuid.Parse(textProperty(row, "uuid"))
	if err != nil || slices.Contains(placeholderUUIDs[:], id) {
		return ""
	}
	return id.String()
}

// identify reads the host's system UUID as the session's first query. The
// startup check records it for the node's identity; a collection compares it
// and fails when the address reaches another machine, so that machine's samples
// never reach the node. A failed read fails the startup check, but only logs a
// warning in a collection, whose host the startup check identified. It reports
// whether the host answered.
func (c *Collector) identify(parent, ctx context.Context, session querySession) (reached bool, err error) {
	rows, err := session.Query(ctx, querySystemUUID)
	if err != nil {
		if ctx.Err() != nil {
			return false, c.interrupted(parent, ctx)
		}
		if wmiquery.SessionFailed(err) {
			// WinRM connects and logs in with the first query.
			return false, safeTransportError("failed to open WMI session", err)
		}
		return true, c.failedIdentification(safeTransportError("system UUID WMI query failed", err))
	}
	if len(rows) != 1 {
		return true, c.failedIdentification(publicError("system UUID WMI query did not return one instance"))
	}

	id := parseSystemUUID(rows[0])
	if c.vnode == nil {
		c.systemUUID = id
		return true, nil
	}
	if id != c.systemUUID {
		return true, publicError("host system UUID differs from the one read when the job started")
	}
	return true, nil
}

// failedIdentification fails the startup check, which has no identity for the
// node yet, and is a warning in a collection.
func (c *Collector) failedIdentification(err error) error {
	if c.vnode == nil {
		return err
	}
	c.Limit("wmi:system UUID", 1, time.Minute).Warning(err)
	return nil
}

// missedCollectionsBeforeStale is how many collections in a row a host can miss
// before the Agent marks its generated node stale.
const missedCollectionsBeforeStale = 3

// nodeStaleAfter is how long the generated node can go without data before the
// Agent marks it stale. A collection runs for up to timeout, so two successful
// collections are at most update_every + timeout apart; the timeout term keeps
// a slow host from flapping. The Agent counts whole seconds, so it rounds up.
func nodeStaleAfter(updateEvery int, timeout time.Duration) time.Duration {
	d := time.Duration(missedCollectionsBeforeStale*updateEvery)*time.Second + timeout
	return (d + time.Second - 1).Truncate(time.Second)
}

// canonicalEndpoint is the configured host in one spelling per target: an
// unmapped IP address, or a lowercase DNS name without the trailing dot.
func canonicalEndpoint(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// nodeGUID derives the generated node's GUID from the host's SMBIOS system
// UUID, so the node follows the machine through address changes and renames. A
// host that reports no usable UUID is identified by its configured endpoint.
func nodeGUID(systemUUID, host string) string {
	name := systemUUID
	if name == "" {
		name = canonicalEndpoint(host)
	}
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte("wmi:"+name)).String()
}

// newVirtualNode creates the job's generated node for the host identified by
// systemUUID (see nodeGUID); the inventory later replaces the hostname with the
// Windows computer name. A failed collection publishes nothing on the node, so
// the Agent marks it stale once staleAfter passes without a successful
// collection.
func newVirtualNode(systemUUID, host string, staleAfter time.Duration) *vnodes.VirtualNode {
	stale := confopt.Duration(staleAfter)
	return &vnodes.VirtualNode{
		GUID:       nodeGUID(systemUUID, host),
		Hostname:   canonicalEndpoint(host),
		Labels:     map[string]string{"_vnode_type": "wmi", "_os": "windows", "address": host},
		StaleAfter: &stale,
	}
}
