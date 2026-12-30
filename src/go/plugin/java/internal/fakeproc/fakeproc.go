// SPDX-License-Identifier: GPL-3.0-or-later

// Package fakeproc builds procfs directories for tests.
package fakeproc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// PID exceeds the kernel's maximum, so no real process can have it.
const PID = 1 << 23

// startTime is when every fake JVM starts, in ticks of 10 ms.
const startTime = 12345

// JVMAge is the age of the fake JVMs. Younger ones are not eligible.
const JVMAge = 10 * time.Second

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
	r.SetAge(JVMAge)
	r.Write("1/stat", Stat("systemd", "S", 1))
	r.Write("1/comm", "systemd\n")
	r.Write("self/status", Status(990, 990))
	r.Write("self/uid_map", userIDs)
	r.Write(accountFile, "root:x:0:0:root:/root:/bin/bash\n")
	return r
}

// userIDs is the user namespace of a host.
const userIDs = "         0          0 4294967295\n"

// The local account file as the reading process sees it.
const accountFile = "self/root/etc/passwd"

// JVM returns an eligible JVM of one account. The JAR name has no version, and a
// service of the same name runs it.
func JVM(pid int, uid uint32, jar string) jvm.Process {
	name := strings.TrimSuffix(jar, ".jar")
	return jvm.Process{
		ID: procfs.ID{
			PID:       pid,
			StartTime: startTime,
		},
		UID: uid,
		GID: uid + 1,
		JAR: jar,
		Application: jvm.Application{
			Name:    name,
			Service: name,
		},
		Unit:        name + ".service",
		RunningUnit: name + ".service",
		Age:         JVMAge,
		Monitorable: true,
		Eligible:    true,
	}
}

// SetAge changes the age of all fake JVMs.
func (r Root) SetAge(age time.Duration) {
	r.t.Helper()
	uptime := startTime*10*time.Millisecond + age
	r.Write("uptime", fmt.Sprintf("%.2f 0.00\n", uptime.Seconds()))
}

// Add writes the entries of an eligible JVM. The plugin can list the processes at any
// time, so the name that makes it a JVM comes last.
func (r Root) Add(p jvm.Process) {
	r.t.Helper()
	cgroup := "/system.slice/" + p.Application.Service + ".service"
	if p.Application.Service == "" {
		cgroup = "/user.slice/user-1.slice/session-1.scope"
		if p.Application.Account != strconv.FormatUint(uint64(p.UID), 10) {
			r.AddAccount(p.UID, p.Application.Account)
		}
	}
	r.WriteOf(p.PID, "cmdline", "/usr/bin/java\x00-jar\x00/private/"+p.JAR+"\x00--password=not-returned\x00")
	r.WriteOf(p.PID, "stat", Stat("java", "S", p.StartTime))
	r.WriteOf(p.PID, "status", Status(p.UID, p.GID))
	r.WriteOf(p.PID, "uid_map", userIDs)
	r.WriteOf(p.PID, "cgroup", "0::"+cgroup+"\n")
	r.WriteOf(p.PID, "task/1/comm", "java\n")
	r.WriteOf(p.PID, "comm", "java\n")
}

// AddAccount appends to the local account file.
func (r Root) AddAccount(uid uint32, name string) {
	r.t.Helper()
	data, err := os.ReadFile(r.path(accountFile))
	require.NoError(r.t, err)
	r.Write(accountFile, fmt.Sprintf("%s%s:x:%d:%[3]d::/nonexistent:/bin/false\n", data, name, uid))
}

// StartAgent adds the thread of the Netdata extension.
func (r Root) StartAgent(pid int) {
	r.t.Helper()
	r.StartThread(pid, jvm.AgentThread)
}

// StartThread adds a thread.
func (r Root) StartThread(pid int, name string) {
	r.t.Helper()
	r.WriteOf(pid, "task/2/comm", name+"\n")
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

// Write replaces a file. A reader gets the old or the new content.
func (r Root) Write(path, content string) {
	r.t.Helper()
	path = r.path(path)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(r.t, os.WriteFile(path+".new", []byte(content), 0o600))
	require.NoError(r.t, os.Rename(path+".new", path))
}

// Extend makes an entry this large without using disk space.
func (r Root) Extend(pid int, entry string, size int64) {
	r.t.Helper()
	f, err := os.OpenFile(procfs.Path(r.Dir, pid, entry), os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(r.t, err)
	defer f.Close()
	require.NoError(r.t, f.Truncate(size))
}

// Remove ends a process, if it exists. All its entries disappear at once.
func (r Root) Remove(pid int) {
	r.t.Helper()
	process := strconv.Itoa(pid)
	ended := r.path("ended-" + process)
	if err := os.Rename(r.path(process), ended); !errors.Is(err, os.ErrNotExist) {
		require.NoError(r.t, err)
	}
	require.NoError(r.t, os.RemoveAll(ended))
}

func (r Root) path(path string) string { return filepath.Join(r.Dir, path) }

func Stat(comm, state string, start uint64) string {
	return fmt.Sprintf("1 (%s) %s %s%d 0", comm, state, strings.Repeat("0 ", 18), start)
}

func Status(uid, gid uint32) string {
	return fmt.Sprintf("Uid:\t%[1]d\t%[1]d\t%[1]d\t%[1]d\nGid:\t%[2]d\t%[2]d\t%[2]d\t%[2]d\nNSpid:\t42\n", uid, gid)
}
