// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) verifyConfig() error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	return nil
}

func (c *Collector) initSupervisorClient(ctx context.Context) (supervisorClient, error) {
	u, err := web.ParseURL(c.URL)
	if err != nil {
		return nil, fmt.Errorf("parse 'url': %w", err)
	}
	return newSupervisorRPCClient(ctx, u, c.ClientConfig)
}
