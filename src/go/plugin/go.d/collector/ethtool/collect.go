// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"context"
	"errors"
)

// pollModules reads every enabled module and returns the readings by interface. The first readings of a module
// select its charts. A module whose read fails is disabled for the rest of the job; the poll fails only when no
// module reports readings.
func (c *Collector) pollModules(ctx context.Context) (map[string]moduleDDM, error) {
	readings := make(map[string]moduleDDM, len(c.modules))
	for _, mod := range c.modules {
		if mod.disabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		ddm, err := c.readModule(mod.iface)
		// ethtool runs until it exits or reaches its own timeout, whatever the poll's context. When the poll was
		// canceled meanwhile, the result is dropped and the module stays enabled, even if the read failed.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			mod.disabled = true
			c.Errorf("interface %q: %v (not read again until the job restarts)", mod.iface, err)
			continue
		}

		if mod.metrics == nil {
			mod.metrics = newModuleMetrics(mod.meter, ddm)
		}
		readings[mod.iface] = ddm
	}
	if len(readings) == 0 {
		return nil, errors.New("no interface reported DDM readings")
	}
	return readings, nil
}

// readModule runs ethtool -m for an interface and parses the DDM readings of its module.
func (c *Collector) readModule(iface string) (moduleDDM, error) {
	output, err := c.ethtool.moduleEEPROM(iface)
	if err != nil {
		return moduleDDM{}, err
	}
	return parseModuleEEPROM(output)
}
