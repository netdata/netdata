// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package eventjournal

import (
	"errors"
	"syscall"
)

// IsDiskFull reports whether err means that the disk or the quota has no space left.
func IsDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
