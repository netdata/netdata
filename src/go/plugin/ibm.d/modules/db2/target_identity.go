// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package db2

import (
	"errors"
	"net"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/ibm.d/pkg/dbdriver"
)

// inputDatabase is the input key of the database a job connects to.
const inputDatabase = "database"

// TargetIdentity names the monitored database for high availability by the
// HOSTNAME, PORT and DATABASE keywords of its connection string. The database
// is part of the target because one instance serves several databases and the
// job's metrics belong to the one it connects to; DB2 folds its name to upper
// case. Credentials and other keywords are left out.
//
// A connection string without HOSTNAME names a data source or database alias
// that the client's catalog or ini files resolve on each Agent, to a local or
// a remote server; it declares nothing. So does one without PORT, whose port
// the client's own configuration supplies, one that does not parse, that
// repeats a keyword it reads, or whose host is a secret reference. A local
// host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.Config.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	attrs, ok := dbdriver.ParseODBCAttributes(cfg.DSN)
	if !ok {
		return ownershipunit.TargetIdentity{}, nil
	}
	host, hostOK := attrs.Single("HOSTNAME")
	port, portOK := attrs.Single("PORT")
	database, databaseOK := attrs.Single("DATABASE")
	if !hostOK || !portOK || !databaseOK || host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	if strings.TrimSpace(port) == "" {
		// The client then takes the port from its own configuration. A local
		// host is still local.
		if _, err := ownershipunit.AddressTarget(host, 0); errors.Is(err, ownershipunit.ErrLocalTarget) {
			return ownershipunit.TargetIdentity{}, err
		}
		return ownershipunit.TargetIdentity{}, nil
	}
	identity, err := ownershipunit.AddressTarget(net.JoinHostPort(host, port), 0)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	identity.Input[inputDatabase] = strings.ToUpper(database)
	return identity, nil
}
