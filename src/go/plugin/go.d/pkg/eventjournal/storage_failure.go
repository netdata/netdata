// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// IsStorageFailure reports temporary storage failures such as a full disk,
// exhausted quota or a Windows sharing conflict. A job that owns a SharedWriter
// can start and let a later write retry the open.
//
// A full disk is not always an ENOSPC: a file system that writes to new blocks each time, such as Btrfs, also fails
// when it changes a file whose space is reserved. The journal SDK then reports a failed writer.
func IsStorageFailure(err error) bool {
	return isDiskFull(err) || isInUse(err) || errors.Is(err, sdkjournal.ErrWriterFailed)
}
