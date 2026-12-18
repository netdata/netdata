// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

// D-Bus calls of fakeSystemd.
const (
	callConnect             = "connect"
	callGetVersion          = "get version"
	callGetTransient        = "get transient"
	callListUnits           = "list units"
	callListUnitsByPatterns = "list units by patterns"
	callListUnitFiles       = "list unit files"
)

// fakeSystemd answers from its current state, the way systemd of that version does.
type fakeSystemd struct {
	version   int
	units     []dbus.UnitStatus
	transient []string
	unitFiles []dbus.UnitFile

	failing         string // the call that fails
	onListUnitFiles func()

	calls  map[string]int
	closed int
}

var errFakeSystemd = errors.New("fake systemd error")

func (s *fakeSystemd) call(name string) error {
	if s.calls == nil {
		s.calls = make(map[string]int)
	}
	s.calls[name]++
	if s.failing == name {
		return errFakeSystemd
	}
	return nil
}

func (s *fakeSystemd) connect() (systemdConn, error) {
	return s, s.call(callConnect)
}

func (s *fakeSystemd) Close() {
	s.closed++
}

func (s *fakeSystemd) GetManagerPropertyContext(_ context.Context, prop string) (string, error) {
	if prop != "Version" {
		return "", fmt.Errorf("unexpected manager property %q", prop)
	}
	return fmt.Sprintf(`"%d.6-1"`, s.version), s.call(callGetVersion)
}

func (s *fakeSystemd) GetUnitPropertyContext(_ context.Context, unit, prop string) (*dbus.Property, error) {
	if prop != "Transient" {
		return nil, fmt.Errorf("unexpected unit property %q", prop)
	}
	return &dbus.Property{
		Name:  prop,
		Value: godbus.MakeVariant(slices.Contains(s.transient, unit)),
	}, s.call(callGetTransient)
}

func (s *fakeSystemd) ListUnitsContext(context.Context) ([]dbus.UnitStatus, error) {
	return slices.Clone(s.units), s.call(callListUnits)
}

func (s *fakeSystemd) ListUnitsByPatternsContext(
	_ context.Context,
	states, patterns []string,
) ([]dbus.UnitStatus, error) {
	if s.version < 230 {
		return nil, errors.New("unknown method")
	}
	units := slices.DeleteFunc(slices.Clone(s.units), func(u dbus.UnitStatus) bool {
		return len(states) > 0 && !slices.Contains(states, u.ActiveState) || !matchesAny(patterns, u.Name)
	})
	return units, s.call(callListUnitsByPatterns)
}

func (s *fakeSystemd) ListUnitFilesByPatternsContext(
	ctx context.Context,
	_, patterns []string,
) ([]dbus.UnitFile, error) {
	if s.version < 230 {
		return nil, errors.New("unknown method")
	}
	if s.onListUnitFiles != nil {
		s.onListUnitFiles()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files := slices.DeleteFunc(slices.Clone(s.unitFiles), func(f dbus.UnitFile) bool {
		return !matchesAny(patterns, path.Base(f.Path))
	})
	return files, s.call(callListUnitFiles)
}

func matchesAny(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		ok, err := path.Match(pattern, name)
		return ok && err == nil
	})
}

func loadedUnit(name, state string) dbus.UnitStatus {
	return dbus.UnitStatus{
		Name:        name,
		LoadState:   "loaded",
		ActiveState: state,
	}
}

func installedUnitFile(name, state string) dbus.UnitFile {
	return dbus.UnitFile{
		Path: "/usr/lib/systemd/system/" + name,
		Type: state,
	}
}
