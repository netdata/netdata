// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package eventjournal

// These systems delete files in use, so every refusal has another reason.
const systemRefusesInUse = false

func mayBeInUse(error) bool { return false }

func isInUse(error) bool { return false }
