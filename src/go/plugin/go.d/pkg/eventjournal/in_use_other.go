// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package eventjournal

import "os"

// These systems delete files in use, so every refusal has another reason.
var systemDeletion = deletionRules{
	remove:     os.Remove,
	mayBeInUse: func(error) bool { return false },
	isInUse:    isInUse,
}

func isInUse(error) bool { return false }
