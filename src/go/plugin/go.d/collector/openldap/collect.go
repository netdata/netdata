// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/go-ldap/ldap/v3"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) readMonitor(ctx context.Context) ([]metrix.SampleValue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config)
		if err := conn.connect(ctx); err != nil {
			return nil, fmt.Errorf("connect to LDAP server: %w", err)
		}
		c.conn = conn
	}

	counters, err := c.search(ctx, newLdapMonitorCountersSearchRequest())
	if err != nil {
		return nil, err
	}
	operations, err := c.search(ctx, newLdapOperationsSearchRequest())
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// All charts are static. A missing reading leaves a gap even on the first poll.
	values := make([]metrix.SampleValue, len(monitorFields))
	for i := range values {
		values[i] = math.NaN()
	}
	c.collectMonitorCounters(counters, values)
	c.collectOperations(operations, values)
	for _, v := range values {
		if !math.IsNaN(v) {
			return values, nil
		}
	}
	return nil, errors.New("no metrics collected")
}

func (c *Collector) search(ctx context.Context, req *ldap.SearchRequest) ([]*ldap.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := c.conn.search(req)
	if err != nil {
		c.Cleanup(ctx)
		return nil, fmt.Errorf("search %s: %w", req.BaseDN, err)
	}
	return resp.Entries, nil
}

func (c *Collector) readAttribute(entry *ldap.Entry, name string) (int64, bool) {
	s := entry.GetAttributeValue(name)
	if s == "" {
		c.Debugf("entry '%s' does not have attribute '%s'", entry.DN, name)
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		c.Debugf("invalid integer for attribute '%s' in entry '%s'", name, entry.DN)
		return 0, false
	}
	return v, true
}
