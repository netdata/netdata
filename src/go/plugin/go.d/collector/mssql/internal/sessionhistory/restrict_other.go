// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package sessionhistory

// restrictDir does nothing: the modes of the directories and files keep other users out.
func restrictDir(string) error { return nil }
