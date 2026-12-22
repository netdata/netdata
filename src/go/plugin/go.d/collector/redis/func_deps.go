// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis/redisfunc"
)

// funcDeps gives the Functions the job's client without exposing the collector to them.
type funcDeps struct {
	collector *Collector
}

func (d funcDeps) Client() (redisfunc.Client, error) {
	return d.collector.currentClient()
}
