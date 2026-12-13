// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"errors"

	"github.com/go-sql-driver/mysql"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored server for high availability by the
// network and address of its DSN as written. Two jobs on one server are one
// target whatever database, user or parameters they use. A job configured
// through my.cnf, without a DSN, or whose DSN does not parse (for example a
// DSN that is one secret reference), declares nothing and is identified by its
// job name: the file is read only when the job starts and can differ between
// Agents. A Unix socket or a local host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN   string `yaml:"dsn"`
		MyCNF string `yaml:"my.cnf"`
	}{DSN: c.DSN, MyCNF: c.MyCNF}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if cfg.MyCNF != "" || cfg.DSN == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	dsn, err := mysql.ParseDSN(cfg.DSN)
	if err != nil {
		return ownershipunit.TargetIdentity{}, nil
	}
	if isLocalDSN(dsn) {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"network": dsn.Net,
		"address": dsn.Addr,
	}}, nil
}

// isLocalDSN reports whether a parsed DSN reaches the server through a Unix
// socket or a local host. The address keeps its form as written otherwise.
func isLocalDSN(dsn *mysql.Config) bool {
	if dsn.Net == "unix" {
		return true
	}
	_, err := ownershipunit.AddressTarget(dsn.Addr, 0)
	return errors.Is(err, ownershipunit.ErrLocalTarget)
}
