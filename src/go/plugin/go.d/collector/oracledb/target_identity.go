// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored database for high availability by the
// listener host and port of its oracle:// DSN and the service name, since one
// listener serves several databases. Credentials and other parameters are not
// part of it. A DSN that names its servers in a connect descriptor (connStr)
// or a server list declares nothing: the job falls back to its name.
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
	service := strings.Trim(u.Path, "/")
	for key, values := range u.Query() {
		switch strings.ToUpper(key) {
		case "CONNSTR", "SERVER":
			return ownershipunit.TargetIdentity{}, nil
		case "SERVICE NAME":
			service = values[0]
		}
	}
	identity, err := ownershipunit.URLTarget(cfg.DSN, nil)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	identity.Input["service"] = strings.ToLower(service)
	return identity, nil
}
