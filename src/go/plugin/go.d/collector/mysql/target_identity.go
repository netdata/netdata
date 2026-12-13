// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mysqldsn"
)

// TargetIdentity names the monitored server for high availability by the
// network and address of its DSN, read by mysqldsn.Target. Two jobs on one
// server are one target whatever database, user or parameters they use. A job
// configured through my.cnf declares nothing and is identified by its job
// name: the file is read only when the job starts and can differ between
// Agents.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN   string `yaml:"dsn"`
		MyCNF string `yaml:"my.cnf"`
	}{DSN: c.DSN, MyCNF: c.MyCNF}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if cfg.MyCNF != "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	return mysqldsn.Target(cfg.DSN)
}
