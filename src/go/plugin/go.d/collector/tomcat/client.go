// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathStatus is the status page of the Tomcat Manager application. It is an HTML page without the XML=true query.
const urlPathStatus = "/manager/status"

var (
	errNoConnectors = publicError("the Tomcat status has no connectors")
	errSameChartID  = publicError("two Tomcat connectors have the same chart ID")
)

func (c *Collector) fetchStatus(ctx context.Context) (*statusResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatus)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}
	req.URL.RawQuery = "XML=true"

	var status statusResponse
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &status); err != nil {
		return nil, explainStatusCode(err)
	}
	if len(status.Connectors) == 0 {
		return nil, errNoConnectors
	}
	if err := checkChartIDs(status.Connectors); err != nil {
		return nil, err
	}
	return &status, nil
}

// publicError returns an error whose message stays visible for jobs that use secret references.
func publicError(message string) error { return dyncfg.NewPublicError(message, errors.New(message)) }

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		// Tomcat gives the same answer to a locked user, even when the password is right.
		message = "Tomcat rejected the login; check the username and password, and that the user is not locked"
	case web.IsStatusCode(err, http.StatusForbidden):
		// The Manager checks the client address before the login.
		message = "Tomcat Manager denied access; check the addresses that it allows and the roles of the user"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "Tomcat Manager not found; check that it is installed and that the URL is correct"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}

// chartIDReplacer changes a connector name as chartengine does when it builds a chart ID from it.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// checkChartIDs returns an error when two connectors share a chart ID, because their values would add up in one chart.
// This can happen to connectors on Unix sockets: their names contain the path of the socket. The names come from Tomcat,
// so they are not part of the public message.
func checkChartIDs(connectors []connectorStatus) error {
	names := make(map[string]string, len(connectors))
	for i := range connectors {
		name := connectors[i].name()
		id := chartIDReplacer.Replace(name)
		if other, ok := names[id]; ok {
			return fmt.Errorf("%w: %q and %q", errSameChartID, other, name)
		}
		names[id] = name
	}
	return nil
}
