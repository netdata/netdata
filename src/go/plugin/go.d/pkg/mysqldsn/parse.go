// SPDX-License-Identifier: GPL-3.0-or-later

package mysqldsn

import (
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
)

var errInvalidDSN = errors.New("invalid DSN, expected [user[:password]@][network[(address)]]/dbname[?param=value]")

// Parse parses a DSN as the MySQL driver does. Its errors never show the password, unlike the driver's: in a DSN
// without the '@' or the '/', the driver takes the password for the network or the database and prints it.
//
// A network or an address the driver cannot dial is an error: it is how a DSN without the '@' looks, and the dial error
// prints it.
func Parse(dsn string) (*mysql.Config, error) {
	// Without its parameters, so that the errors of the second call can only be about the parameters.
	cfg, err := mysql.ParseDSN(withoutParams(dsn))
	if err != nil {
		return nil, errInvalidDSN
	}
	switch cfg.Net {
	case "tcp", "tcp4", "tcp6":
		if strings.Contains(cfg.Addr, "(") {
			return nil, errInvalidDSN
		}
	case "unix":
	default:
		return nil, errInvalidDSN
	}

	cfg, err = mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid DSN parameters: %w", err)
	}
	return cfg, nil
}
