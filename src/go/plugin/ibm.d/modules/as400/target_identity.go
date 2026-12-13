// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package as400

import (
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/ibm.d/pkg/dbdriver"
)

// defaultDatabaseServerPort is the IBM i database host server port, which the
// collector uses when the configuration names no port.
const defaultDatabaseServerPort = 8471

// TargetIdentity names the monitored IBM i system for high availability by
// the host and port the collector connects to. A dsn, when set, replaces the
// other connection options, as Init does: its SYSTEM and PORT keywords name
// the system. Otherwise hostname and port do. A port that is omitted or 0 is
// the database host server port, which the collector then leaves out of the
// connection string. The library list (database) and credentials select no
// other system and are left out.
//
// A dsn without SYSTEM names a data source that an ini file resolves on each
// Agent; it declares nothing, as does one that does not parse, that repeats a
// keyword it reads, or whose host is a secret reference. A local host is
// local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN      string `yaml:"dsn"`
		Hostname string `yaml:"hostname"`
		Port     string `yaml:"port"`
	}{DSN: c.Config.DSN, Hostname: c.Config.Hostname, Port: strconv.Itoa(c.Config.Port)}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	host, port := strings.TrimSpace(cfg.Hostname), strings.TrimSpace(cfg.Port)
	if strings.TrimSpace(cfg.DSN) != "" {
		attrs, ok := dbdriver.ParseODBCAttributes(cfg.DSN)
		if !ok {
			return ownershipunit.TargetIdentity{}, nil
		}
		var hostOK, portOK bool
		host, hostOK = attrs.Single("SYSTEM")
		port, portOK = attrs.Single("PORT")
		if !hostOK || !portOK {
			return ownershipunit.TargetIdentity{}, nil
		}
	}
	if host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	if n, err := strconv.ParseUint(port, 10, 16); err == nil && n == 0 {
		port = ""
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(host, port), defaultDatabaseServerPort)
}
