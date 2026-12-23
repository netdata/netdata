// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// IsStorageFailure reports whether err means that the disk under a stream does not work at the moment, normally because
// it or the quota is full. Such a failure passes without a change of the configuration, so a job that owns a
// SharedWriter can start anyway.
//
// A full disk is not always an ENOSPC: a file system that writes to new blocks each time, such as Btrfs, also fails
// when it changes a file whose space is reserved. The journal SDK then reports a failed writer.
func IsStorageFailure(err error) bool {
	return isDiskFull(err) || errors.Is(err, sdkjournal.ErrWriterFailed)
}
