// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// environment is what any account can see of the namespaces and the root
// filesystem of a process. The namespace links themselves need privileges.
type environment struct {
	status procfs.Status
	// netDevice is the procfs file of the network namespace.
	netDevice os.FileInfo
	uidMap    string
	root      string
}

func readEnvironment(dir string) (environment, error) {
	status, err := procfs.ReadStatus(dir)
	if err != nil {
		return environment{}, err
	}
	netDevice, err := os.Stat(filepath.Join(dir, "net/dev"))
	if err != nil {
		return environment{}, err
	}
	uidMap, err := os.ReadFile(filepath.Join(dir, "uid_map"))
	if err != nil {
		return environment{}, err
	}
	mounts, err := os.ReadFile(filepath.Join(dir, "mountinfo"))
	if err != nil {
		return environment{}, err
	}
	root := rootMount(string(mounts))
	if root == "" {
		return environment{}, errors.New("no root filesystem")
	}
	return environment{
		status:    status,
		netDevice: netDevice,
		uidMap:    string(uidMap),
		root:      root,
	}, nil
}

// rootMount names the filesystem and the directory in it that a process sees as
// "/". The last mount hides earlier ones.
func rootMount(mountinfo string) string {
	const (
		device     = 2
		directory  = 3
		mountPoint = 4
	)
	root := ""
	for line := range strings.SplitSeq(mountinfo, "\n") {
		if f := strings.Fields(line); len(f) > mountPoint && f[mountPoint] == "/" {
			root = f[device] + " " + f[directory]
		}
	}
	return root
}

// refusal explains why target does not share the environment of e. A mount
// namespace alone is accepted, because systemd's PrivateTmp creates one.
func (e environment) refusal(target environment) string {
	switch {
	case e.status.PIDNamespaces != target.status.PIDNamespaces:
		return "Different pid namespace is unsupported"
	case e.uidMap != target.uidMap:
		return "Different user namespace is unsupported"
	case !os.SameFile(e.netDevice, target.netDevice):
		return "Different net namespace is unsupported"
	case e.root != target.root:
		return "Different root filesystem is unsupported"
	}
	return ""
}
