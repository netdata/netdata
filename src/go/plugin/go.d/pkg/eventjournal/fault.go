// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"runtime"
	"runtime/debug"
)

var errJournalFault = errors.New("cannot read a journal file: the disk failed, or it is a full tmpfs")

// catchFault returns errJournalFault for a memory fault in read. The journal SDK maps the files it reads. Access to a
// mapped file raises a fault when the disk cannot read it, and on a full tmpfs also for a part that was never written.
// The fault would otherwise end the whole plugin. It covers only the goroutine that runs read.
func catchFault(read func() error) (err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		reason := recover()
		if reason == nil {
			return
		}
		// Only a fault has an address. A nil pointer is a defect and has none.
		_, isFault := reason.(interface {
			runtime.Error
			Addr() uintptr
		})
		if !isFault {
			panic(reason)
		}
		err = errJournalFault
	}()
	return read()
}
