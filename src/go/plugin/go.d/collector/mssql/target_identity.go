// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultPort is the port the driver dials for a server without an instance
// name or port.
const defaultPort = 1433

// TargetIdentity names the monitored SQL Server for high availability by the
// host and port of its DSN and the instance name, which selects one of several
// instances behind a host. Credentials, the database and other parameters are
// not part of it. It reads the sqlserver:// URL and the ADO keyword forms as
// the driver does, without its I/O. An ODBC DSN, a named pipe or a DSN with
// quoted values, whose split needs the driver's quoting rules, declares
// nothing; a quote inside a secret reference does not count. A shared memory
// connection or a local host, such as "." or "(local)", is local to each
// Agent, and so is a local host in a sqlserver:// URL that is not read
// otherwise, such as one whose port is a secret reference. An instance name
// that holds a reference is kept as written.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	dsn := strings.TrimSpace(cfg.DSN)
	endpoint, ok := mssqlServer(dsn)
	if !ok {
		return unreadEndpoint(dsn)
	}
	switch endpoint.protocol {
	case "", "tcp":
	case "lpc":
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	default:
		return ownershipunit.TargetIdentity{}, nil
	}

	host, instance := endpoint.server, ""
	if i := ownershipunit.IndexAnyOutsideReferences(host, `\`); i >= 0 {
		host, instance = host[:i], host[i+1:]
	}
	host = strings.TrimSpace(host)
	switch strings.ToLower(host) {
	case ".", "(local)", "":
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	// The driver asks the SQL Browser for an instance's port only when the
	// DSN names no port; a numeric port of zero counts as none.
	port := strings.TrimSpace(endpoint.port)
	if n, err := strconv.ParseUint(port, 10, 16); err == nil && n == 0 {
		port = ""
	}
	if port != "" {
		instance = ""
	} else if instance == "" {
		port = strconv.Itoa(defaultPort)
	}

	identity, err := ownershipunit.AddressTarget(net.JoinHostPort(host, port), 0)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	if !ownershipunit.HasReference(instance) {
		instance = strings.ToLower(instance)
	}
	if instance != "" {
		identity.Input["instance"] = instance
	}
	return identity, nil
}

// unreadEndpoint is the identity of a DSN whose endpoint mssqlServer does not
// read. A sqlserver:// URL names its server in the authority, and the driver
// rejects a query key that repeats it, so a local host is local whatever the
// port: also one written as a secret reference, which does not parse, or one
// a key that holds a reference may set. Anything else declares nothing.
func unreadEndpoint(dsn string) (ownershipunit.TargetIdentity, error) {
	if strings.HasPrefix(dsn, "sqlserver://") {
		if _, err := ownershipunit.URLTarget(dsn, nil); errors.Is(err, ownershipunit.ErrLocalTarget) {
			return ownershipunit.TargetIdentity{}, err
		}
	}
	return ownershipunit.TargetIdentity{}, nil
}

// mssqlEndpoint is the server, port and protocol a DSN names.
type mssqlEndpoint struct {
	server   string
	port     string
	protocol string
}

// mssqlServer reads the endpoint of a sqlserver:// URL or an ADO DSN without
// quoted values, as msdsn does: URL query keys are case-insensitive and a
// port in both the authority and the query is an error; in an ADO DSN a
// protocol prefix and ",port" belong to the server value, and a later port
// keyword overrides them. In an ADO DSN, a delimiter inside a secret
// reference, such as a command line with ';', separates nothing. A key that
// holds a reference, which could name the server, reads as no endpoint.
func mssqlServer(dsn string) (endpoint mssqlEndpoint, ok bool) {
	switch {
	case dsn == "", strings.HasPrefix(dsn, "odbc:"), ownershipunit.IndexAnyOutsideReferences(dsn, `"`) >= 0:
		return mssqlEndpoint{}, false
	case strings.HasPrefix(dsn, "sqlserver://"):
		u, parsed := ownershipunit.ParseURL(dsn)
		if !parsed {
			return mssqlEndpoint{}, false
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil {
			host, port = u.Host, ""
		}
		if path := strings.TrimPrefix(u.Path, "/"); path != "" {
			host += `\` + path
		}
		endpoint = mssqlEndpoint{server: host, port: port}
		for key, values := range ownershipunit.ParseQuery(u.RawQuery) {
			if ownershipunit.HasReference(key) {
				return mssqlEndpoint{}, false
			}
			switch strings.ToLower(key) {
			case "port":
				if endpoint.port != "" || len(values) > 1 {
					return mssqlEndpoint{}, false
				}
				endpoint.port = values[0]
			case "protocol":
				endpoint.protocol = values[len(values)-1]
			}
		}
		return endpoint, true
	}

	for part := range ownershipunit.SplitOutsideReferences(dsn, ";") {
		key, value := part, ""
		if eq := ownershipunit.IndexAnyOutsideReferences(part, "="); eq >= 0 {
			key, value = part[:eq], part[eq+1:]
		}
		if ownershipunit.HasReference(key) {
			return mssqlEndpoint{}, false
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "server", "data source", "address", "network address", "addr":
			for _, protocol := range []string{"tcp", "np", "lpc", "admin"} {
				if rest, found := strings.CutPrefix(value, protocol+":"); found {
					endpoint.protocol, value = protocol, rest
				}
			}
			if parts := slices.Collect(ownershipunit.SplitOutsideReferences(value, ",")); len(parts) == 2 && parts[1] != "" {
				value, endpoint.port = parts[0], parts[1]
			}
			endpoint.server, ok = value, true
		case "port":
			endpoint.port = value
		case "protocol":
			endpoint.protocol = value
		}
	}
	return endpoint, ok
}
