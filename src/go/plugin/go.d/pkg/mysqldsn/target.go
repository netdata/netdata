// SPDX-License-Identifier: GPL-3.0-or-later

// Package mysqldsn parses a MySQL driver DSN without showing its password in
// errors, and reads the server it names for target identities.
package mysqldsn

import (
	"errors"

	"github.com/go-sql-driver/mysql"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// Target declares the server of a DSN of the go-sql-driver/mysql form
// ([user[:password]@][net[(addr)]]/dbname[?params]) for high availability by
// its network and address as the driver normalizes them: a missing tcp
// address is 127.0.0.1:3306 and a missing port is 3306. Credentials, the
// database and the parameters are not part of it. The parameters are cut
// before parsing, since the driver reads none of them for the endpoint and
// parsing some does I/O (loc loads a time zone file).
//
// An empty DSN or one that does not parse, such as one secret reference,
// declares nothing. A Unix socket or a local host is local to each Agent.
func Target(dsn string) (ownershipunit.TargetIdentity, error) {
	if dsn == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	cfg, err := mysql.ParseDSN(withoutParams(dsn))
	if err != nil {
		return ownershipunit.TargetIdentity{}, nil
	}
	if cfg.Net == "unix" {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	if _, err := ownershipunit.AddressTarget(cfg.Addr, 0); errors.Is(err, ownershipunit.ErrLocalTarget) {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"network": cfg.Net,
		"address": cfg.Addr,
	}}, nil
}

// withoutParams returns the DSN without its parameters, which start at the
// first '?' after the last '/', where mysql.ParseDSN looks for them. Both
// count only outside secret references, which resolve first. A database name
// that holds a reference is cut too, so that a '/' inside it, such as in a
// file path, is not the driver's last.
func withoutParams(dsn string) string {
	slash := -1
	for i := 0; ; {
		j := ownershipunit.IndexAnyOutsideReferences(dsn[i:], "/")
		if j < 0 {
			break
		}
		slash = i + j
		i = slash + 1
	}
	if slash < 0 {
		return dsn
	}
	if i := ownershipunit.IndexAnyOutsideReferences(dsn[slash:], "?"); i >= 0 {
		dsn = dsn[:slash+i]
	}
	if ownershipunit.HasReference(dsn[slash+1:]) {
		dsn = dsn[:slash+1]
	}
	return dsn
}
