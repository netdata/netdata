// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"github.com/go-sql-driver/mysql"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored server for high availability by the
// network and address of its DSN as written. Two jobs on one server are one
// target whatever database, user or parameters they use. A job configured
// through my.cnf, without a DSN, or whose DSN does not parse (for example a DSN that is one
// secret reference), declares nothing and is identified by its job name: the
// file is read only when the job starts and can differ between Agents.
func (c *Collector) TargetIdentity() (ownershipunit.TargetIdentity, error) {
	if c.MyCNF != "" || c.DSN == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	cfg, err := mysql.ParseDSN(c.DSN)
	if err != nil {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"network": cfg.Net,
		"address": cfg.Addr,
	}}, nil
}
