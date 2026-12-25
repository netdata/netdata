// SPDX-License-Identifier: GPL-3.0-or-later

package mssqldsn

import (
	"context"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strings"

	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/azuread"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

// OpenConnector returns a connector of the "sqlserver" or the "azuresql" driver whose errors do not show the password
// of the DSN, and whose connection attempts end with their context. It does not dial. Cloud authentication adds its
// settings to the DSN and always uses "azuresql".
func OpenConnector(driverName, dsn string, auth cloudauth.Config) (driver.Connector, error) {
	// The configured DSN, because cloud authentication percent-encodes the one it builds.
	misread := isMisread(dsn)

	if auth.IsEnabled() {
		azureDSN, err := sqladapter.BuildMSSQLAzureADDSN(dsn, auth)
		if err != nil {
			return nil, fmt.Errorf("add cloud_auth to the DSN: %w", err)
		}
		driverName, dsn = sqladapter.MSSQLDriver(auth), azureDSN
	}
	if driverName == sqladapter.MSSQLAzureDriverName {
		return safeConnector{Connector: azureConnector{dsn: dsn}, misread: misread}, nil
	}

	config, err := msdsn.Parse(dsn)
	if err != nil {
		return nil, safeError(err, misread)
	}
	connector := sqlServerConnector{
		Connector: mssqldb.NewConnectorConfig(config),
		dialer:    newDialer(config),
	}
	return safeConnector{Connector: connector, misread: misread}, nil
}

// WithAppName returns the DSN with the name that SQL Server shows for its connections. A DSN that has a name already, or
// that the driver cannot read, stays as it is.
func WithAppName(dsn, name string) string {
	config, err := msdsn.Parse(dsn)
	if err != nil || isMisread(dsn) {
		return dsn
	}
	if _, ok := config.Parameters[msdsn.AppName]; ok {
		return dsn
	}

	scheme, rest, isURL := strings.Cut(dsn, "://")
	named := dsn + ";" + msdsn.AppName + "=" + name
	if isURL && strings.EqualFold(scheme, "sqlserver") {
		separator := "?"
		if strings.Contains(rest, "?") {
			separator = "&"
		}
		named = dsn + separator + url.QueryEscape(msdsn.AppName) + "=" + url.QueryEscape(name)
	}
	if config, err = msdsn.Parse(named); err != nil || config.AppName != name {
		return dsn
	}
	return named
}

// safeConnector hides the errors of a malformed DSN. They can show the password, because the driver took it for the name
// of the server, the instance or the database.
type safeConnector struct {
	driver.Connector
	misread bool // the driver took a part of the password for another part of the DSN
}

func (c safeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, safeError(err, c.misread)
	}
	return conn, nil
}

type sqlServerConnector struct {
	*mssqldb.Connector
	dialer mssqldb.Dialer
}

func (c sqlServerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return connect(ctx, c.Connector, c.dialer)
}

// azureConnector reads the DSN for each connection, as sql.Open does with this driver.
type azureConnector struct {
	dsn string
}

func (c azureConnector) Connect(ctx context.Context) (driver.Conn, error) {
	config, err := msdsn.Parse(c.dsn)
	if err != nil {
		return nil, err
	}
	connector, err := azuread.NewConnector(c.dsn)
	if err != nil {
		return nil, err
	}
	return connect(ctx, connector, newDialer(config))
}

func (azureConnector) Driver() driver.Driver { return &azuread.Driver{} }

func safeError(err error, misread bool) error {
	if misread {
		return misreadError{err}
	}
	return err
}

// misreadError keeps the cause for errors.Is and errors.As, which callers use to report timeouts.
type misreadError struct {
	cause error
}

func (misreadError) Error() string {
	return "the error is not shown because the DSN looks malformed: " +
		"percent-encode special characters in a URL, separate other parameters with semicolons"
}

func (e misreadError) Unwrap() error { return e.cause }

// isMisread reports whether the driver reads a DSN differently than it is meant, so that a part of the password becomes
// another part of the DSN.
func isMisread(dsn string) bool {
	if scheme, rest, ok := strings.Cut(dsn, "://"); ok && strings.EqualFold(scheme, "sqlserver") {
		return isMisreadURL(rest)
	}
	for param := range strings.SplitSeq(strings.TrimPrefix(dsn, "odbc:"), ";") {
		if hasNextParam(param) {
			return true
		}
	}
	return false
}

// isMisreadURL takes a URL without the scheme. A '/', '?' or '#' in the password ends the server part of the URL too
// early, and the '@' that follows the password comes after it.
func isMisreadURL(rest string) bool {
	end := strings.IndexAny(rest, "/?#")
	if end == -1 {
		end = len(rest)
	}
	// Without the '@', the server is "user:password" followed by "host:port".
	server := rest[strings.LastIndex(rest[:end], "@")+1 : end]
	if strings.Count(server, ":") > 1 && !strings.HasPrefix(server, "[") {
		return true
	}

	rest, fragment, _ := strings.Cut(rest[end:], "#")
	path, query, _ := strings.Cut(rest, "?")
	if strings.Contains(path+fragment, "@") {
		return true
	}
	for param := range strings.SplitSeq(query, "&") {
		if hasNextParam(param) || strings.Contains(param, "@") && !canHoldAt(param) {
			return true
		}
	}
	return false
}

// hasNextParam reports whether the value of a parameter has an '='. The next parameters are then a part of the value,
// because something other than a semicolon separates them, for example a space.
func hasNextParam(param string) bool {
	name, value, _ := strings.Cut(param, "=")
	switch strings.ToLower(strings.TrimSpace(name)) {
	case msdsn.Password, "pwd", msdsn.ChangePassword:
		return false
	default:
		return strings.Contains(value, "=")
	}
}

// canHoldAt reports whether a URL parameter is one whose value can have an '@', for example "user id=client@tenant".
func canHoldAt(param string) bool {
	name, _, _ := strings.Cut(param, "=")
	name, err := url.QueryUnescape(name)
	if err != nil {
		return false
	}
	switch strings.ToLower(name) {
	case msdsn.UserID, msdsn.Password, msdsn.Database, msdsn.AppName, msdsn.ServerSpn:
		return true
	default:
		return false
	}
}
