// SPDX-License-Identifier: GPL-3.0-or-later

// Package marker keeps the only record of agent loads. A marker is an empty file
// named after the process that has or may have loaded the agent. The helper
// creates it as root right before the load. java.plugin only reads it.
package marker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// Dir lasts until reboot, outside both varlib and the Agent's RuntimeDirectory,
// because a reinstall or a second installation must never repeat a load.
const Dir = "/run/netdata-java"

// Create fails when the process is already marked.
func Create(dir string, id procfs.ID) error {
	f, err := os.OpenFile(path(dir, id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// Exists returns an error when it cannot tell, which must count as marked before a load.
func Exists(dir string, id procfs.ID) (bool, error) {
	_, err := os.Lstat(path(dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Living returns the marked processes that have not exited. Without the
// directory, nothing has been loaded since boot.
func Living(procRoot, dir string) ([]procfs.ID, error) {
	living, _, err := read(procRoot, dir)
	return living, err
}

// RemoveExited removes only markers of processes that have certainly exited.
func RemoveExited(procRoot, dir string) error {
	_, exited, err := read(procRoot, dir)
	for _, id := range exited {
		err = errors.Join(err, os.Remove(path(dir, id)))
	}
	return err
}

func read(procRoot, dir string) (living, exited []procfs.ID, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the Java load history: %w", err)
	}
	for _, entry := range entries {
		id, ok := parseName(entry.Name())
		switch {
		case !ok:
		case procfs.Exited(procRoot, id):
			exited = append(exited, id)
		default:
			living = append(living, id)
		}
	}
	return living, exited, nil
}

func path(dir string, id procfs.ID) string {
	return filepath.Join(dir, strings.Replace(id.String(), ":", "-", 1))
}

func parseName(name string) (procfs.ID, bool) {
	if strings.Contains(name, ":") {
		return procfs.ID{}, false
	}
	return procfs.ParseID(strings.Replace(name, "-", ":", 1))
}
