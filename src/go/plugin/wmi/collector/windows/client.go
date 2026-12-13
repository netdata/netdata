// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/wmi/collector/windows/internal/wmiquery"
)

// querySession is one collection cycle's WMI session, over either transport.
type querySession interface {
	Query(ctx context.Context, wql string) ([]map[string]any, error)
	Close()
}

func (c *Collector) openSession(ctx context.Context) (querySession, error) {
	if c.Transport == transportWinRM {
		return wmiquery.OpenWinRM(c.Host, c.Username, c.Password, c.winrmTLS), nil
	}
	session, err := wmiquery.OpenDCOM(ctx, c.Host, c.dcomAuth)
	if err != nil {
		return nil, err
	}
	return session, nil
}
