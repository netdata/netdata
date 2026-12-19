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
// which go-ora dials instead of the host, is local to each Agent. A service
// name that holds a secret reference is kept as written, not lowercased. A
// DSN that does not parse, such as one whose port is a secret reference, is
// read for its options and is local for a local host, as URLTarget reads it;
// otherwise it declares nothing.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	dsn := strings.TrimSpace(cfg.DSN)
	var service, sid string
	var query url.Values
	if u, ok := ownershipunit.ParseURL(dsn); ok {
		if u.Scheme != "oracle" {
			return ownershipunit.TargetIdentity{}, nil
		}
		service, query = strings.Trim(u.Path, "/"), ownershipunit.ParseQuery(u.RawQuery)
	} else {
		if scheme, _, _ := strings.Cut(dsn, ":"); !strings.EqualFold(scheme, "oracle") {
			return ownershipunit.TargetIdentity{}, nil
		}
		// URLTarget below then declares no target, only a local host.
		query = rawQuery(dsn)
	}
	// go-ora dials a UNIX SOCKET instead of every server the DSN names, so it
	// is read first: the query is a map, whose order must not decide.
	for key, values := range query {
		if strings.ToUpper(key) == "UNIX SOCKET" && values[0] != "" {
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
		}
	}
	for key, values := range query {
		// A key that holds a reference could name the server.
		if ownershipunit.HasReference(key) {
			return ownershipunit.TargetIdentity{}, nil
		}
		switch strings.ToUpper(key) {
		case "CONNSTR", "SERVER":
			return ownershipunit.TargetIdentity{}, nil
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
	} else if ownershipunit.HasReference(service) {
		identity.Input["service"] = service
	} else {
		identity.Input["service"] = strings.ToLower(service)
	}
	return identity, nil
}

// rawQuery returns the options of a DSN that ParseURL rejects, found as
// url.Parse finds them in the DSN go-ora reads, with secret references as
// single units: the fragment starts at the first '#', then the query after
// the first '?'.
func rawQuery(dsn string) url.Values {
	if i := ownershipunit.IndexAnyOutsideReferences(dsn, "#"); i >= 0 {
		dsn = dsn[:i]
	}
	i := ownershipunit.IndexAnyOutsideReferences(dsn, "?")
	if i < 0 {
		return nil
	}
	return ownershipunit.ParseQuery(dsn[i+1:])
}
