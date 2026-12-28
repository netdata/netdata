// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package eventjournal

import "os"

func openJournalFile(path string) (*os.File, error) { return os.Open(path) }
