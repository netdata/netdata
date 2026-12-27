// SPDX-License-Identifier: GPL-3.0-or-later

// Package fakeproc builds procfs directories for tests.
package fakeproc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

const (
	// PID exceeds the kernel's maximum, so no real process can have it.
	PID = 1 << 23

	hostUIDMap    = "0 0 4294967295\n"
	hostMountInfo = "28 1 254:0 / / rw,relatime shared:1 - ext4 /dev/root rw\n40 28 0:35 / /tmp rw - tmpfs tmpfs rw\n"
)

// Root is a procfs directory of a host without JVMs.
type Root struct {
	t   testing.TB
	Dir string
}

func New(t testing.TB) Root {
	t.Helper()
	r := Root{
		t:   t,
		Dir: t.TempDir(),
	}
	// JVMs that started before tick 12346 are old enough to be eligible.
	r.Write("uptime", "133.45 0.00\n")
	r.Write("1/stat", Stat("systemd", "S", 1))
	r.Write("1/comm", "systemd\n")
	r.Write("self/status", Status(990, 990))
	r.Write("self/net/dev", "")
	r.Write("self/uid_map", hostUIDMap)
	r.Write("self/mountinfo", hostMountInfo)
	return r
}

// JVM returns an eligible JVM of one account.
func JVM(pid int, uid uint32, application string) jvm.Process {
	return jvm.Process{
		ID: procfs.ID{
			PID:       pid,
			StartTime: 12345,
		},
		UID:         uid,
		GID:         uid + 1,
		Application: application,
		Eligible:    true,
	}
}

// Add writes the entries of an eligible JVM.
func (r Root) Add(p jvm.Process) {
	r.t.Helper()
	r.WriteOf(p.PID, "comm", "java\n")
	r.WriteOf(p.PID, "cmdline", "/usr/bin/java\x00-jar\x00/private/"+p.Application+"\x00--password=not-returned\x00")
	r.WriteOf(p.PID, "stat", Stat("java", "S", p.StartTime))
	r.WriteOf(p.PID, "status", Status(p.UID, p.GID))
	r.WriteOf(p.PID, "uid_map", hostUIDMap)
	// systemd's PrivateTmp gives a service its own mounts of the same root.
	r.WriteOf(p.PID, "mountinfo", "50 1 254:0 / / rw,relatime - ext4 /dev/root rw\n51 50 254:0 /private/tmp /tmp rw - ext4 /dev/root rw\n")
	r.WriteOf(p.PID, "task/1/comm", "java\n")
	require.NoError(r.t, os.MkdirAll(r.path(strconv.Itoa(p.PID)+"/net"), 0o700))
	require.NoError(r.t, os.Link(r.path("self/net/dev"), r.path(strconv.Itoa(p.PID)+"/net/dev")))
}

// StartAgent adds the thread of the Netdata extension.
func (r Root) StartAgent(pid int) {
	r.t.Helper()
	r.WriteOf(pid, "task/2/comm", jvm.AgentThread+"\n")
}

func (r Root) WriteOf(pid int, entry, content string) {
	r.t.Helper()
	r.Write(filepath.Join(strconv.Itoa(pid), entry), content)
}

// Link replaces an entry with a symbolic link.
func (r Root) Link(pid int, entry, target string) {
	r.t.Helper()
	path := procfs.Path(r.Dir, pid, entry)
	require.NoError(r.t, os.RemoveAll(path))
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(r.t, os.Symlink(target, path))
}

// Write replaces a file.
func (r Root) Write(path, content string) {
	r.t.Helper()
	path = r.path(path)
	require.NoError(r.t, os.RemoveAll(path))
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(r.t, os.WriteFile(path, []byte(content), 0o600))
}

func (r Root) Remove(pid int) {
	r.t.Helper()
	require.NoError(r.t, os.RemoveAll(r.path(strconv.Itoa(pid))))
}

func (r Root) path(path string) string { return filepath.Join(r.Dir, path) }

func Stat(comm, state string, start uint64) string {
	return fmt.Sprintf("1 (%s) %s %s%d 0", comm, state, strings.Repeat("0 ", 18), start)
}

func Status(uid, gid uint32) string {
	return fmt.Sprintf("Uid:\t%[1]d\t%[1]d\t%[1]d\t%[1]d\nGid:\t%[2]d\t%[2]d\t%[2]d\t%[2]d\nNSpid:\t42\n", uid, gid)
}
