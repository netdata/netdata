// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
)

// MaxGroupNameLen is the longest group name a user may configure. It equals
// the wire limit of the group field.
const MaxGroupNameLen = protocol.OwnershipGroupMax

// A group name is a state file name of the provider and part of its peer
// handshake, so it is limited to characters that are safe in both. It is
// lowercase so that distinct groups keep distinct files on case-insensitive
// file systems, and it is not a Windows device name, which no file can have.
var (
	groupNameRE         = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	windowsDeviceNameRE = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

// ValidateGroupName checks a group name as users configure it: on the
// provider's group and on a job that names its group. The wire accepts any
// group of up to MaxGroupNameLen bytes; this grammar is the stricter rule for
// configured names, so that a job can only name a group a provider can have.
func ValidateGroupName(name string) error {
	switch {
	case name == "":
		return errors.New("group name is empty")
	case len(name) > MaxGroupNameLen:
		return fmt.Errorf("group name exceeds %d characters", MaxGroupNameLen)
	case !groupNameRE.MatchString(name):
		return errors.New("group name must contain only lowercase letters, digits, '_' and '-', " +
			"and start with a letter or digit")
	case windowsDeviceNameRE.MatchString(name):
		return fmt.Errorf("group name %q is reserved", name)
	}
	return nil
}
