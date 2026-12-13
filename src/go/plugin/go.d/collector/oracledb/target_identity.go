// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultPorts give an oracle:// DSN without a port, or with an empty one,
// the listener port go-ora dials.
var defaultPorts = map[string]int{"oracle": 1521}

// TargetIdentity names the monitored database for high availability by the
// listener host and port of its oracle:// DSN and the database go-ora asks the
// listener for, since one listener serves several databases: the SID when the
// DSN sets one (go-ora then sends it instead of the service name), else the
// service name. Credentials and other parameters are not part of it. A DSN
// that names its servers in a connect descriptor (connStr) or a server list
// declares nothing: the job falls back to its name. A DSN with a UNIX SOCKET,
// which go-ora dials instead of the host, is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	u, err := url.Parse(strings.TrimSpace(cfg.DSN))
	if err != nil || u.Scheme != "oracle" {
		return ownershipunit.TargetIdentity{}, nil
	}
	service, sid := strings.Trim(u.Path, "/"), ""
	for key, values := range u.Query() {
		switch strings.ToUpper(key) {
		case "CONNSTR", "SERVER":
			return ownershipunit.TargetIdentity{}, nil
		case "UNIX SOCKET":
			if values[0] != "" {
				return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
			}
		case "SERVICE NAME":
			service = values[0]
		case "SID":
			sid = values[0]
		}
	}
	identity, err := ownershipunit.URLTarget(cfg.DSN, defaultPorts)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	if sid != "" {
		// A SID is kept as written: whether the listener matches it
		// regardless of case depends on the platform.
		identity.Input["sid"] = sid
	} else {
		identity.Input["service"] = strings.ToLower(service)
	}
	return identity, nil
}
