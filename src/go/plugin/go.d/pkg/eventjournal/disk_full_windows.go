// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isDiskFull reports whether err means that the disk or the quota has no space left.
func isDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) ||
		errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED)
}
