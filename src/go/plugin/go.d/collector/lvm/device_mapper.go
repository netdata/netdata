// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// dataDevice returns the device-mapper name of the volume that holds the data of the pool. The kernel has this device
// while the pool is active. LVM joins the names of the group and the volume with a hyphen, and doubles the hyphens
// inside them.
func (id poolID) dataDevice() string {
	return strings.ReplaceAll(id.vg, "-", "--") + "-" + strings.ReplaceAll(id.lv, "-", "--") + "_tdata"
}

// deviceMapperNames returns the names of all device-mapper devices in the kernel, from <sysBlockDir>/dm-*/dm/name.
func deviceMapperNames(sysBlockDir string) (map[string]bool, error) {
	entries, err := os.ReadDir(sysBlockDir)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "dm-") {
			continue
		}
		name, err := os.ReadFile(filepath.Join(sysBlockDir, entry.Name(), "dm", "name"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // The device was removed after the directory was listed.
		}
		if err != nil {
			return nil, err
		}
		names[strings.TrimSpace(string(name))] = true
	}
	return names, nil
}
