// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
)

// TargetIdentity names the monitored server for high availability by the
// host and port of its DSN, read as pgdsn.Target reads it. Credentials, the
// database and other parameters are not part of it.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return pgdsn.Target(cfg.DSN)
}
