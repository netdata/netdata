// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mysqldsn"
)

// TargetIdentity names the monitored ProxySQL admin interface for high
// availability by the network and address of its DSN, read by
// mysqldsn.Target as the mysql collector reads it.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return mysqldsn.Target(cfg.DSN)
}
