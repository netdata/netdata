// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

var systemDeletion = deletionRules{
	refusesInUse: true,
	remove:       os.Remove,
	mayBeInUse:   mayBeInUse,
	isInUse:      isInUse,
}

// mayBeInUse reports whether Windows refused to delete a file for a reason that includes its use. A mapped file gives
// "access is denied", the same answer as a missing permission.
func mayBeInUse(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || isInUse(err)
}

// isInUse reports whether Windows refused to delete or rename a file only because of its use.
func isInUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_USER_MAPPED_FILE)
}
