// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"strconv"
	"strings"
)

const queryDisk = "SELECT DeviceID, Size, FreeSpace, FileSystem, VolumeSerialNumber, Access FROM Win32_LogicalDisk " +
	"WHERE DriveType = 3"

type diskSpace struct {
	mountPoint   string
	fileSystem   string
	serialNumber string
	avail        sample
	used         sample
}

// Win32_LogicalDisk Access value of media that can only be read.
const accessReadOnly = 1

// readDisks leaves out read-only drives, as the native Windows Agent does, so
// a full read-only volume does not hold a disk space alert forever.
func (o *observations) readDisks(rows []map[string]any) bool {
	var usable bool
	for _, row := range rows {
		drive, _ := row["deviceid"].(string)
		if strings.TrimSpace(drive) == "" {
			continue
		}
		size := readUnsigned(row["size"])
		free := readUnsigned(row["freespace"])
		if !free.valid {
			continue
		}
		usable = true
		if access := readUnsigned(row["access"]); access.valid && access.value == accessReadOnly {
			continue
		}
		o.drives = append(o.drives, diskSpace{
			mountPoint:   drive,
			fileSystem:   fileSystem(row),
			serialNumber: volumeSerialNumber(row),
			avail:        free,
			used:         used(size, free),
		})
	}
	return len(rows) == 0 || usable
}

// fileSystem names an unformatted volume's file system "unknown", as the
// native Windows Agent does.
func fileSystem(row map[string]any) string {
	if name := textProperty(row, "filesystem"); name != "" {
		return name
	}
	return "unknown"
}

// volumeSerialNumber formats WMI's hexadecimal serial as the native Windows
// Agent does: 0x and uppercase digits without leading zeros, and 0x0 when the
// serial is unknown.
func volumeSerialNumber(row map[string]any) string {
	n, _ := strconv.ParseUint(textProperty(row, "volumeserialnumber"), 16, 32)
	return "0x" + strings.ToUpper(strconv.FormatUint(n, 16))
}
