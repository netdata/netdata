// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	"encoding/xml"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type queues struct {
	XMLName xml.Name      `xml:"queues"`
	Items   []destination `xml:"queue"`
}

type topics struct {
	XMLName xml.Name      `xml:"topics"`
	Items   []destination `xml:"topic"`
}

type destination struct {
	Name  string `xml:"name,attr"`
	Stats stats  `xml:"stats"`
}

type stats struct {
	// Decode size for XML validation. The unprocessed count uses the two totals.
	Size          int64 `xml:"size,attr"`
	ConsumerCount int64 `xml:"consumerCount,attr"`
	EnqueueCount  int64 `xml:"enqueueCount,attr"`
	DequeueCount  int64 `xml:"dequeueCount,attr"`
}

func (c *Collector) fetch(ctx context.Context, page string, dst any) error {
	path := fmt.Sprintf("/%s/xml/%s.jsp", c.Webadmin, page)
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return fmt.Errorf("create %s request: %w", page, err)
	}
	if err := web.DoHTTP(c.httpClient).RequestXML(req, dst); err != nil {
		return fmt.Errorf("fetch %s: %w", page, err)
	}
	return nil
}
