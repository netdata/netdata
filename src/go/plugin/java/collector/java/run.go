// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

func (c *Collector) run(ctx context.Context, ready func()) error {
	if c.isTerminal() {
		return errors.New("interactive Java attachment is disabled")
	}
	if !c.LiveInstrumentation {
		ready()
		<-ctx.Done()
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	registration, err := c.host.Register(c.included.MatchString)
	if errors.Is(err, host.ErrStopped) {
		return collectorapi.PermanentError(err)
	}
	if err != nil {
		return err
	}
	defer registration.Withdraw()
	c.registration = registration
	ready()
	return registration.Wait(ctx)
}
