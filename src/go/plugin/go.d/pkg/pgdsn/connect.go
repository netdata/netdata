// SPDX-License-Identifier: GPL-3.0-or-later

package pgdsn

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const formatHint = "percent-encode special characters in a URL, quote a keyword value that contains spaces"

var errInvalidDSN = errors.New("invalid DSN: " + formatHint)

// ParseConfig is pgx.ParseConfig with errors that do not show the password, and with a check for target_session_attrs
// that runs only built-in functions.
func ParseConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, safeError(err)
	}
	useBuiltInServerCheck(cfg)
	return cfg, nil
}

// OpenConnector returns a connector that connects with the settings of ParseConfig, and whose errors do not show the
// password. It does not dial. Every connection parses the DSN again, so it uses the current password file.
func OpenConnector(dsn string) (driver.Connector, error) {
	return SafeConnector(dsnConnector(dsn)), nil
}

type dsnConnector string

func (dsnConnector) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

func (dsn dsnConnector) Connect(ctx context.Context) (driver.Conn, error) {
	cfg, err := ParseConfig(string(dsn))
	if err != nil {
		return nil, err
	}
	return stdlib.GetConnector(*cfg).Connect(ctx)
}

// useBuiltInServerCheck makes the check that target_session_attrs asks for run PostgreSQL's own pg_is_in_recovery(). The
// driver calls it without a schema while it connects, so the search_path of the database could make it a function of
// another user, which would run with the rights of the monitoring user.
func useBuiltInServerCheck(cfg *pgx.ConnConfig) {
	check := cfg.ValidateConnect
	switch {
	case check == nil,
		isSameCheck(check, pgconn.ValidateConnectTargetSessionAttrsReadWrite),
		isSameCheck(check, pgconn.ValidateConnectTargetSessionAttrsReadOnly):
		// They run SHOW, which does not look up a name.
	case isSameCheck(check, pgconn.ValidateConnectTargetSessionAttrsPrimary):
		cfg.ValidateConnect = checkRecovery("f", pgconn.ErrStandbyConnection)
	case isSameCheck(check, pgconn.ValidateConnectTargetSessionAttrsStandby):
		cfg.ValidateConnect = checkRecovery("t", pgconn.ErrPrimaryConnection)
	default:
		cfg.ValidateConnect = checkOnCatalogPath(check)
	}
}

func isSameCheck(a, b pgconn.ValidateConnectFunc) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func checkRecovery(want string, otherwise error) pgconn.ValidateConnectFunc {
	return func(ctx context.Context, conn *pgconn.PgConn) error {
		result, err := conn.Exec(ctx, "select pg_catalog.pg_is_in_recovery()").ReadAll()
		if err != nil {
			return err
		}
		if string(result[0].Rows[0][0]) != want {
			return otherwise
		}
		return nil
	}
}

// checkOnCatalogPath runs a check of the driver in a transaction that looks names up in pg_catalog. The check for
// prefer-standby needs it, because only the driver can create its error. PgBouncer refuses the transaction when it pools
// statements.
func checkOnCatalogPath(check pgconn.ValidateConnectFunc) pgconn.ValidateConnectFunc {
	return func(ctx context.Context, conn *pgconn.PgConn) error {
		if _, err := conn.Exec(ctx, "BEGIN; SET LOCAL search_path = pg_catalog, pg_temp").ReadAll(); err != nil {
			return err
		}
		checkErr := check(ctx, conn)
		if _, err := conn.Exec(ctx, "COMMIT").ReadAll(); err != nil {
			return errors.Join(checkErr, err)
		}
		// The driver can keep a server that it does not prefer, and it knows one by the type of this error.
		return checkErr
	}
}

// SafeConnector returns a pgx connector whose errors do not show the password of its DSN.
func SafeConnector(connector driver.Connector) driver.Connector {
	return safeConnector{connector}
}

type safeConnector struct {
	driver.Connector
}

func (c safeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, safeError(err)
	}
	return conn, nil
}

// safeError replaces the pgx errors that can show the password. pgx quotes a DSN it cannot parse and masks only the
// passwords it recognizes. When it can parse a malformed DSN, the password can become a part of the host, the database
// or the user name, which a connection error prints.
func safeError(err error) error {
	if _, ok := errors.AsType[*pgconn.ParseConfigError](err); ok {
		// A certificate or key file that cannot be read is also a parse error.
		if fileErr, ok := errors.AsType[*fs.PathError](err); ok && !strings.ContainsAny(fileErr.Path, "@=") {
			return fmt.Errorf("invalid DSN: %w", fileErr)
		}
		return errInvalidDSN
	}
	if connectErr, ok := errors.AsType[*pgconn.ConnectError](err); ok && looksMisread(connectErr.Config) {
		return misreadError{err}
	}
	return err
}

// looksMisread reports whether a name holds a character that separates the parts of a DSN. A database can have such a
// name, so this must not refuse a connection, only hide its error. A user name with '@' is common in the cloud.
func looksMisread(cfg *pgconn.Config) bool {
	if strings.ContainsAny(cfg.Host+cfg.Database, "@=") || strings.Contains(cfg.User, "=") {
		return true
	}
	for _, fallback := range cfg.Fallbacks {
		if strings.ContainsAny(fallback.Host, "@=") {
			return true
		}
	}
	// With a '?' in the password, the rest of the URL becomes a server parameter.
	for name, value := range cfg.RuntimeParams {
		if name != "application_name" && strings.Contains(name+value, "@") {
			return true
		}
	}
	return false
}

// misreadError keeps the cause for errors.As, which callers use to classify connection failures.
type misreadError struct {
	cause error
}

func (misreadError) Error() string {
	return "cannot connect; the error is not shown because the DSN looks malformed: " + formatHint
}

func (e misreadError) Unwrap() error { return e.cause }
