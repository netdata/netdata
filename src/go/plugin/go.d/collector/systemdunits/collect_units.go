// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/coreos/go-systemd/v22/dbus"
)

const transientProperty = "Transient"

var unitStates = []string{"active", "inactive", "activating", "deactivating", "failed"}

func (c *Collector) collectUnits(ctx context.Context, conn systemdConnection, check bool) (int, error) {
	units, err := c.listUnits(ctx, conn)
	if err != nil {
		return 0, err
	}

	var transient map[string]bool
	if c.SkipTransient {
		transient = make(map[string]bool, len(units))
	}
	count := 0
	for _, unit := range units {
		if unit.LoadState != "loaded" {
			continue
		}
		unit.Name = cleanUnitName(unit.Name)
		if c.systemdVersion < 230 && !c.unitSr.MatchString(unit.Name) {
			continue
		}
		name, typ, ok := extractUnitNameType(unit.Name)
		if !ok {
			continue
		}
		if c.SkipTransient {
			skip, ok := c.unitTransient[unit.Name]
			if !ok {
				skip, err = c.isTransient(ctx, conn, unit.Name)
				if err != nil {
					return 0, err
				}
			}
			transient[unit.Name] = skip
			if skip {
				continue
			}
		}
		count++
		if !check {
			c.metrics.writeUnit(name, typ, unit.ActiveState)
		}
	}
	c.unitTransient = transient
	c.Debugf("got total/selected %d/%d units", len(units), count)
	return count, nil
}

func (c *Collector) listUnits(ctx context.Context, conn systemdConnection) ([]dbus.UnitStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	// ListUnitsByPatterns was added in systemd 230.
	if c.systemdVersion >= 230 {
		units, err := conn.ListUnitsByPatternsContext(ctx, unitStates, c.Include)
		if err != nil {
			return nil, fmt.Errorf("error on ListUnitsByPatterns: %w", err)
		}
		return units, nil
	}
	units, err := conn.ListUnitsContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("error on ListUnits: %w", err)
	}
	return units, nil
}

func (c *Collector) isTransient(ctx context.Context, conn systemdConnection, unit string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	prop, err := conn.GetUnitPropertyContext(ctx, unit, transientProperty)
	if err != nil {
		return false, fmt.Errorf("error on GetUnitProperty: %w", err)
	}
	return strings.Trim(prop.Value.String(), "\"") == "true", nil
}

func extractUnitNameType(name string) (string, string, bool) {
	idx := strings.LastIndexByte(name, '.')
	if idx <= 0 {
		return "", "", false
	}
	return name[:idx], name[idx+1:], true
}

func cleanUnitName(name string) string {
	// dev-disk-by\x2duuid-DE44\x2dCEE0.device => dev-disk-by-uuid-DE44-CEE0.device
	if strings.IndexByte(name, '\\') == -1 {
		return name
	}
	v, err := strconv.Unquote("\"" + name + "\"")
	if err != nil {
		return name
	}
	return v
}
