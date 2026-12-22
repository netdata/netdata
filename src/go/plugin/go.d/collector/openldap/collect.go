// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"context"
	"errors"
	"strconv"

	"github.com/go-ldap/ldap/v3"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func (c *Collector) collect(ctx context.Context) error {
	values, err := c.queryMonitor(ctx)
	if err != nil {
		return err
	}
	c.monitor.ObservePoint(metrix.MeasureSetPoint{
		Values: values[:],
	})
	return nil
}

// queryMonitor reads the counters and the operations of the monitor database over the connection kept between polls.
// A failed search closes the connection, and the next poll opens a new one.
func (c *Collector) queryMonitor(ctx context.Context) (*monitorValues, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config)
		if err := conn.connect(ctx); err != nil {
			return nil, err
		}
		c.conn = conn
	}

	counters, err := c.search(ctx, counterSearch)
	if err != nil {
		return nil, err
	}
	operations, err := c.search(ctx, operationSearch)
	if err != nil {
		return nil, err
	}

	values := newMonitorValues()
	c.readCounters(counters, values)
	c.readOperations(operations, values)
	if values.empty() {
		err := errors.New("no metrics collected")
		return nil, dyncfg.NewPublicError(err.Error(), err)
	}
	return values, nil
}

func (c *Collector) search(ctx context.Context, req *ldap.SearchRequest) ([]*ldap.Entry, error) {
	entries, err := c.conn.search(req)
	if err != nil {
		c.disconnect()
		return nil, err
	}
	return entries, ctx.Err()
}

func (c *Collector) disconnect() {
	if c.conn != nil {
		c.conn.disconnect()
		c.conn = nil
	}
}

// newMonitorSearch asks for the attributes of every entry of an object class, at baseDN and below it.
func newMonitorSearch(baseDN, objectClass string, attributes ...string) *ldap.SearchRequest {
	return &ldap.SearchRequest{
		BaseDN:       baseDN,
		Scope:        ldap.ScopeWholeSubtree,
		DerefAliases: ldap.NeverDerefAliases,
		Filter:       "(objectClass=" + objectClass + ")",
		Attributes:   attributes,
	}
}

func (c *Collector) readAttribute(entry *ldap.Entry, name string) (metrix.SampleValue, bool) {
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
	return metrix.SampleValue(v), true
}
