// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// fetchInventory reads all queues and topics. It fails when either page does, so a destination is never taken for a
// deleted one because its page could not be read.
func (c *Collector) fetchInventory(ctx context.Context) (*inventory, error) {
	var queues queuesPage
	if err := c.fetchPage(ctx, "queues.jsp", &queues); err != nil {
		return nil, err
	}

	var topics topicsPage
	if err := c.fetchPage(ctx, "topics.jsp", &topics); err != nil {
		return nil, err
	}

	// The topics page adds a space to the end of each name.
	for i := range topics.Items {
		topics.Items[i].Name = strings.TrimSuffix(topics.Items[i].Name, " ")
	}

	return &inventory{
		queues: queues.Items,
		topics: topics.Items,
	}, nil
}

// fetchPage reads an XML page of the Web Console.
func (c *Collector) fetchPage(ctx context.Context, name string, page any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path.Join(c.Webadmin, "xml", name))
	if err != nil {
		return fmt.Errorf("create %s request: %w", name, err)
	}
	if err := web.DoHTTP(c.httpClient).RequestXML(req, page); err != nil {
		return explainStatusCode(err)
	}
	return nil
}

var errNothingToMonitor = publicError(
	"no queues or topics to monitor; check that ActiveMQ has them and that the filters accept them")

// publicError returns an error whose message stays visible for jobs that use secret references.
func publicError(message string) error { return dyncfg.NewPublicError(message, errors.New(message)) }

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		message = "ActiveMQ rejected the login; check the username and password"
	case web.IsStatusCode(err, http.StatusForbidden):
		message = "ActiveMQ denied access; check that the user has a role for the Web Console"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "ActiveMQ Web Console not found; check the URL and the 'webadmin' path"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
