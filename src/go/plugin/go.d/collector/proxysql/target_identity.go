// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"errors"

	"github.com/go-sql-driver/mysql"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored ProxySQL admin interface for high
// availability by the network and address of its DSN as written, as the
// mysql collector does. User, password and parameters are not part of it. A
// DSN that does not parse, such as one secret reference, declares nothing; a
// Unix socket or a local host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if cfg.DSN == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	dsn, err := mysql.ParseDSN(cfg.DSN)
	if err != nil {
		return ownershipunit.TargetIdentity{}, nil
	}
	if dsn.Net == "unix" {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	if _, err := ownershipunit.AddressTarget(dsn.Addr, 0); errors.Is(err, ownershipunit.ErrLocalTarget) {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"network": dsn.Net,
		"address": dsn.Addr,
	}}, nil
}
