// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"

	"golang.org/x/sys/windows"
)

// openJournalFile opens a file for reading in the same way as the journal SDK, so that both can read the same files.
// os.Open uses the backup flag. With SeBackupPrivilege, Windows Server 2022 then also opens a file that another program
// does not share.
func openJournalFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}
