// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// restrictedAccess gives full access to SYSTEM, which runs the Agent, and to administrators, and to nobody else.
// Everything in the directory inherits it.
const restrictedAccess = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// restrictDir creates a directory that other local users cannot read, although they can read the Agent log directory.
// A directory that inherits its permissions loses them. One that has its own keeps them: an administrator set them.
func restrictDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if own, err := hasOwnPermissions(dir); err != nil || own {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(restrictedAccess)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(
		dir,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	); err != nil {
		return err
	}
	// A file system without permissions can accept them and ignore them.
	own, err := hasOwnPermissions(dir)
	if err == nil && !own {
		err = errors.New("the file system does not keep permissions")
	}
	return err
}

// hasOwnPermissions reports whether the path inherits no permissions.
func hasOwnPermissions(path string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	control, _, err := sd.Control()
	return control&windows.SE_DACL_PROTECTED != 0, err
}
