// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql/driver"
	"net/url"
	"regexp"
	"strings"

	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/azuread"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

// safeConnector is a connector whose errors do not show the password of the DSN. A malformed DSN can put the password
// in the name of the server or the instance, which the driver prints. Metrics and Functions show these errors.
type safeConnector struct {
	driver.Connector
	misread bool // the driver took a part of the password for another part of the DSN
}

func newSafeConnector(driverName, dsn string, misread bool) (driver.Connector, error) {
	if driverName == sqladapter.MSSQLAzureDriverName {
		return safeConnector{Connector: azureConnector{dsn: dsn}, misread: misread}, nil
	}

	connector, err := mssqldb.NewConnector(dsn)
	if err != nil {
		return nil, hidePassword(err, misread)
	}
	return safeConnector{Connector: connector, misread: misread}, nil
}

func (c safeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, hidePassword(err, c.misread)
	}
	return conn, nil
}

// azureConnector connects as sql.Open does with this driver: without the context, so that the timeout of a query does
// not interrupt a slow token request.
type azureConnector struct {
	dsn string
}

func (c azureConnector) Connect(context.Context) (driver.Conn, error) { return c.Driver().Open(c.dsn) }

func (azureConnector) Driver() driver.Driver { return &azuread.Driver{} }

// rePasswordParam finds the password in an error. When the parameters of a DSN are separated with spaces, the driver
// takes all of them for the server or the port.
var rePasswordParam = regexp.MustCompile(`(?i)(password|pwd)\s*=`)

func hidePassword(err error, misread bool) error {
	if misread || rePasswordParam.MatchString(err.Error()) {
		return misreadError{err}
	}
	return err
}

// misreadError keeps the cause for errors.Is and errors.As, which Functions use to report timeouts.
type misreadError struct {
	cause error
}

func (misreadError) Error() string {
	return "the error is not shown because the DSN looks malformed: " +
		"percent-encode special characters in a URL, separate other parameters with semicolons"
}

func (e misreadError) Unwrap() error { return e.cause }

// isMisreadURL reports whether the driver reads a URL DSN differently than it is meant. A '/', '?' or '#' in the
// password ends the server part of the URL too early, and the '@' that follows the password comes after it.
func isMisreadURL(dsn string) bool {
	scheme, rest, ok := strings.Cut(dsn, "://")
	if !ok || !strings.EqualFold(scheme, "sqlserver") {
		return false
	}
	end := strings.IndexAny(rest, "/?#")
	if end == -1 {
		return false
	}
	rest, fragment, _ := strings.Cut(rest[end:], "#")
	path, query, _ := strings.Cut(rest, "?")
	if strings.Contains(path+fragment, "@") {
		return true
	}
	for param := range strings.SplitSeq(query, "&") {
		if strings.Contains(param, "@") && !canHoldAt(param) {
			return true
		}
	}
	return false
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
