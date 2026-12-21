// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	"context"
	"errors"
	"strings"
)

func (c *Collector) pollModules(ctx context.Context) (map[string]moduleDDM, error) {
	reports := make(map[string]moduleDDM, len(c.modules))
	for iface := range strings.FieldsSeq(c.OpticInterfaces) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mod := c.modules[iface]
		if mod.ignored {
			continue
		}

		ddm, err := c.readModule(iface)
		// RunNDSudo owns its timeout. Cancellation must not disable the interface.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			mod.ignored = true
			c.Errorf("failed to collect DDM readings for %s: %v", iface, err)
			continue
		}
		if mod.metrics == nil {
			mod.metrics = newModuleMetrics(mod.meter, ddm)
		}

		// A repeated interface contributes the last value of each field in this poll.
		if previous, ok := reports[iface]; ok {
			for i, value := range ddm {
				if value == nil {
					ddm[i] = previous[i]
				}
			}
		}
		reports[iface] = ddm
	}
	if len(reports) == 0 {
		return nil, errors.New("no metrics collected")
	}
	return reports, nil
}

func (c *Collector) readModule(iface string) (moduleDDM, error) {
	data, err := c.exec.moduleEeprom(iface)
	if err != nil {
		return moduleDDM{}, err
	}
	return parseEEPROM(data)
}
