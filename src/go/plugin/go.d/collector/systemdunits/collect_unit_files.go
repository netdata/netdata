// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
)

// unitFileStates are the unit file states that have a dimension.
// See "is-enabled" in https://www.man7.org/linux/man-pages/man1/systemctl.1.html.
var unitFileStates = []string{
	"enabled",
	"enabled-runtime",
	"linked",
	"linked-runtime",
	"alias",
	"masked",
	"masked-runtime",
	"static",
	"disabled",
	"indirect",
	"generated",
	"transient",
	"bad",
}

type unitFile struct {
	name  string // for example, "ssh.service"
	typ   string // "service"
	state string // "enabled"
}

// refreshUnitFiles updates the list of unit files if it is time to do so. After a failure, it tries again at the next
// collection.
func (c *Collector) refreshUnitFiles(ctx context.Context) error {
	now := time.Now()
	if !c.CollectUnitFiles || len(c.IncludeUnitFiles) == 0 || !now.After(c.nextUnitFileListing) {
		return nil
	}

	conn, err := c.openConnection(ctx)
	if err != nil {
		return err
	}
	if c.systemdVersion < patternQueriesVersion {
		return nil
	}
	listed, err := c.listUnitFiles(ctx, conn)
	if err != nil {
		c.closeConnection()
		return fmt.Errorf("list unit files: %w", err)
	}

	c.Debugf("monitoring %d unit files", len(listed))
	c.unitFiles = newUnitFiles(listed)
	c.nextUnitFileListing = now.Add(c.CollectUnitFilesEvery.Duration())
	return nil
}

func (c *Collector) listUnitFiles(ctx context.Context, conn systemdConn) ([]dbus.UnitFile, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	return conn.ListUnitFilesByPatternsContext(ctx, nil, c.IncludeUnitFiles)
}

func newUnitFiles(listed []dbus.UnitFile) []unitFile {
	files := make([]unitFile, 0, len(listed))
	for _, file := range listed {
		name := unescapeUnitName(filepath.Base(file.Path))
		files = append(files, unitFile{
			name:  name,
			typ:   strings.TrimPrefix(filepath.Ext(name), "."),
			state: strings.ToLower(file.Type),
		})
	}
	return files
}
