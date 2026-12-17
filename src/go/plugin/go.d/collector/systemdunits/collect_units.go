// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/coreos/go-systemd/v22/dbus"
)

// unitStates are the unit states that have a dimension.
var unitStates = []string{"active", "inactive", "activating", "deactivating", "failed"}

type unit struct {
	fullName string // with decoded escapes, for example "ssh.service"
	name     string // "ssh"
	typ      string // "service"
	state    string // "active"
}

// queryUnits returns the units to monitor.
func (c *Collector) queryUnits(ctx context.Context) ([]unit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := c.openConnection(ctx)
	if err != nil {
		return nil, err
	}

	units, err := c.selectUnits(ctx, conn)
	if err != nil {
		c.closeConnection()
		return nil, err
	}
	return units, nil
}

func (c *Collector) selectUnits(ctx context.Context, conn systemdConn) ([]unit, error) {
	listed, err := c.listUnits(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("list units: %w", err)
	}

	units := make([]unit, 0, len(listed))
	for _, status := range listed {
		if status.LoadState != "loaded" {
			continue
		}
		fullName := unescapeUnitName(status.Name)
		name, typ, ok := splitUnitName(fullName)
		if !ok {
			continue
		}
		units = append(units, unit{
			fullName: fullName,
			name:     name,
			typ:      typ,
			state:    status.ActiveState,
		})
	}

	if c.SkipTransient {
		if units, err = c.dropTransientUnits(ctx, conn, units); err != nil {
			return nil, err
		}
	}
	c.Debugf("monitoring %d of %d listed units", len(units), len(listed))
	return units, nil
}

// listUnits returns the units that match the 'include' patterns.
func (c *Collector) listUnits(ctx context.Context, conn systemdConn) ([]dbus.UnitStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if c.systemdVersion >= patternQueriesVersion {
		return conn.ListUnitsByPatternsContext(ctx, unitStates, c.Include)
	}

	units, err := conn.ListUnitsContext(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(units, func(status dbus.UnitStatus) bool {
		return !c.unitMatcher.MatchString(unescapeUnitName(status.Name))
	}), nil
}

// dropTransientUnits removes the transient units from the list. It asks systemd about each unit once while the unit
// stays in the list.
func (c *Collector) dropTransientUnits(ctx context.Context, conn systemdConn, units []unit) ([]unit, error) {
	transientUnits := make(map[string]bool, len(units))
	for _, u := range units {
		transient, ok := c.transientUnits[u.fullName]
		if !ok {
			var err error
			if transient, err = c.isTransientUnit(ctx, conn, u.fullName); err != nil {
				return nil, fmt.Errorf("check whether unit %q is transient: %w", u.fullName, err)
			}
		}
		transientUnits[u.fullName] = transient
	}
	c.transientUnits = transientUnits

	return slices.DeleteFunc(units, func(u unit) bool { return transientUnits[u.fullName] }), nil
}

func (c *Collector) isTransientUnit(ctx context.Context, conn systemdConn, fullName string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	prop, err := conn.GetUnitPropertyContext(ctx, fullName, "Transient")
	if err != nil {
		return false, err
	}
	transient, _ := prop.Value.Value().(bool)
	return transient, nil
}

// splitUnitName splits "ssh.service" into "ssh" and "service".
func splitUnitName(fullName string) (name, typ string, ok bool) {
	idx := strings.LastIndexByte(fullName, '.')
	if idx <= 0 {
		return "", "", false
	}
	return fullName[:idx], fullName[idx+1:], true
}

// unescapeUnitName decodes the escapes that systemd uses in unit names:
// "dev-disk-by\x2duuid-DE44\x2dCEE0.device" becomes "dev-disk-by-uuid-DE44-CEE0.device".
func unescapeUnitName(name string) string {
	if !strings.Contains(name, `\`) {
		return name
	}
	unescaped, err := strconv.Unquote(`"` + name + `"`)
	if err != nil {
		return name
	}
	return unescaped
}
