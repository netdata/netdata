// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"errors"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) initEndpoint() error {
	u, err := web.ParseURL(c.URL)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("use an HTTP or HTTPS statistics channel URL without a query or fragment")
	}
	path := strings.TrimSuffix(u.Path, "/")
	switch {
	case strings.HasSuffix(path, "/json/v1"):
		c.useXML = false
	case strings.HasSuffix(path, "/xml/v3"):
		c.useXML = true
	default:
		return errors.New("url must end in /json/v1 or /xml/v3")
	}
	return nil
}
