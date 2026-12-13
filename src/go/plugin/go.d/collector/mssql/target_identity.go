// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"net"
	"net/url"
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
// nothing. A shared memory connection or a local host, such as "." or
// "(local)", is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	server, port, ok := mssqlServer(strings.TrimSpace(cfg.DSN))
	if !ok {
		return ownershipunit.TargetIdentity{}, nil
	}

	protocol, rest, hasProtocol := strings.Cut(server, ":")
	if hasProtocol && !strings.Contains(rest, ":") {
		switch strings.ToLower(protocol) {
		case "lpc":
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
		case "tcp":
			server = rest
		default:
			return ownershipunit.TargetIdentity{}, nil
		}
	}
	if host, serverPort, found := strings.Cut(server, ","); found && serverPort != "" {
		server, port = host, serverPort
	}
	host, instance, _ := strings.Cut(server, `\`)
	host = strings.TrimSpace(host)
	switch strings.ToLower(host) {
	case ".", "(local)", "":
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	if port == "" && instance == "" {
		port = strconv.Itoa(defaultPort)
	}

	identity, err := ownershipunit.AddressTarget(net.JoinHostPort(host, strings.TrimSpace(port)), 0)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	if instance != "" {
		identity.Input["instance"] = strings.ToLower(instance)
	}
	return identity, nil
}

// mssqlServer returns the server and port of a sqlserver:// URL or an ADO
// DSN without quoted values.
func mssqlServer(dsn string) (server, port string, ok bool) {
	switch {
	case dsn == "", strings.HasPrefix(dsn, "odbc:"), strings.Contains(dsn, `"`):
		return "", "", false
	case strings.HasPrefix(dsn, "sqlserver://"):
		u, err := url.Parse(dsn)
		if err != nil {
			return "", "", false
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil {
			host, port = u.Host, ""
		}
		if path := strings.TrimPrefix(u.Path, "/"); path != "" {
			host += `\` + path
		}
		return host, port, true
	}

	for part := range strings.SplitSeq(dsn, ";") {
		key, value, _ := strings.Cut(part, "=")
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "server", "data source", "address", "network address", "addr":
			server, ok = value, true
		case "port":
			port = value
		}
	}
	return server, port, ok
}
