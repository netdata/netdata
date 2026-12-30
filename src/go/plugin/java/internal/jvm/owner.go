// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// maxCgroups leaves room for a longest path in each of a dozen hierarchies.
const maxCgroups = 64 << 10

const serviceSuffix = ".service"

// readUnit returns the systemd service that runs the process, or an empty string
// outside a service.
func readUnit(procRoot string, pid int) (string, error) {
	data, err := procfs.ReadBounded(procfs.Path(procRoot, pid, "cgroup"), maxCgroups)
	if err != nil {
		return "", err
	}
	return parseUnit(string(data)), nil
}

// parseUnit takes the outermost service of the cgroup v2 path. An account can
// only add cgroups below its own service or below user.slice, where the units
// belong to a login session.
func parseUnit(cgroups string) string {
	for line := range strings.SplitSeq(cgroups, "\n") {
		path, ok := strings.CutPrefix(line, "0::/")
		if !ok {
			continue
		}
		if strings.HasPrefix(path, "user.slice/") {
			return ""
		}
		for group := range strings.SplitSeq(path, "/") {
			unit, ok := strings.CutSuffix(group, serviceSuffix)
			if !ok {
				continue
			}
			// systemd puts an underscore in front of units that look like a file of
			// the kernel, such as memory.service.
			return strings.TrimPrefix(unit, "_") + serviceSuffix
		}
	}
	return ""
}

// unitFile leaves out the instance of a service from a template.
func unitFile(unit string) string {
	if template, _, ok := strings.Cut(unit, "@"); ok {
		return template + "@" + serviceSuffix
	}
	return unit
}

// serviceName returns the unit file without what is the same for every service.
func serviceName(unit string) string {
	return strings.TrimSuffix(strings.TrimSuffix(unit, serviceSuffix), "@")
}

// accountNames resolves the accounts of one list. It reads only the local account
// file, because a network directory can be slow or missing. The names must not
// depend on that, as they are part of the job name.
type accountNames struct {
	procRoot string
	names    map[uint32]string
}

// name returns the UID when the account has no local name.
func (a *accountNames) name(uid uint32) (string, error) {
	if a.names == nil {
		// This is /etc/passwd, but tests have their own.
		data, err := os.ReadFile(filepath.Join(a.procRoot, "self/root/etc/passwd"))
		if err != nil {
			return "", err
		}
		a.names = parseAccounts(string(data))
	}
	if name := a.names[uid]; name != "" {
		return name, nil
	}
	return strconv.FormatUint(uint64(uid), 10), nil
}

func parseAccounts(passwd string) map[uint32]string {
	names := make(map[uint32]string)
	for line := range strings.SplitSeq(passwd, "\n") {
		fields := strings.SplitN(line, ":", 4)
		if len(fields) != 4 {
			continue
		}
		uid, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			continue
		}
		name := fields[0]
		if _, err := strconv.ParseUint(name, 10, 64); err == nil {
			// It would be mistaken for the UID of another account.
			continue
		}
		// The system uses the first name of an account, too.
		if names[uint32(uid)] == "" {
			names[uint32(uid)] = name
		}
	}
	return names
}
