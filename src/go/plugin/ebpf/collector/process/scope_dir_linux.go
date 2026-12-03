// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Hold the private directory open and locked until both listeners have closed.
// The lock survives socket cleanup and the kernel releases it on process death.
func openScopeDirectory() (*os.File, error) {
	run := os.Getenv("NETDATA_RUN_DIR")
	if run == "" {
		run = "/run/netdata"
	}
	if !filepath.IsAbs(run) {
		return nil, fmt.Errorf("invalid Netdata run directory for process sockets: %q", run)
	}
	// Match the pathname used by the C publishers, including its length.
	run = strings.TrimRight(run, "/")
	dir := run + "/ebpf-process"
	if len(dir+"/cgroups.sock") >= len(unix.RawSockaddrUnix{}.Path) {
		return nil, fmt.Errorf("process socket pathname in %q: %w", dir, unix.ENAMETOOLONG)
	}
	if run == "" {
		run = "/"
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	parent, err := unix.Open(run, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("open Netdata run directory %q: %w", run, err)
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if err := unix.Fstat(parent, &st); err != nil {
		return nil, err
	}
	uid := uint32(os.Getuid())
	if (st.Uid != uid && st.Uid != 0) || st.Mode&0o002 != 0 || (st.Mode&0o020 != 0 && st.Gid != uint32(os.Getgid())) {
		return nil, fmt.Errorf("unsafe owner or permissions on Netdata run directory %q", run)
	}
	if err := unix.Mkdirat(parent, "ebpf-process", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("create process socket directory: %w", err)
	}
	fd, err := unix.Openat(parent, "ebpf-process", flags, 0)
	if err != nil {
		return nil, fmt.Errorf("open process socket directory: %w", err)
	}
	f := os.NewFile(uintptr(fd), dir)
	if err = unix.Fstat(fd, &st); err == nil {
		if st.Uid != uid || st.Mode&0o777 != 0o700 {
			err = fmt.Errorf("process socket directory %q must be owned by uid %d with mode 0700", dir, uid)
		} else {
			err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("claim process socket directory: %w", err)
	}
	return f, nil
}

func listenScope(dir *os.File, role string) (*net.UnixListener, error) {
	name := role + ".sock"
	fd := int(dir.Fd())
	var st unix.Stat_t
	switch err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		if st.Mode&unix.S_IFMT != unix.S_IFSOCK || st.Uid != uint32(os.Getuid()) {
			return nil, fmt.Errorf("unexpected file at %s", filepath.Join(dir.Name(), name))
		}
		// All instances acquire the same directory lock before binding.
		if err := unix.Unlinkat(fd, name, 0); err != nil {
			return nil, err
		}
	case !errors.Is(err, unix.ENOENT):
		return nil, err
	}
	// Linux has no bindat. Bind and unlink relative to the verified directory.
	addr := &net.UnixAddr{Net: "unixpacket", Name: fmt.Sprintf("/proc/self/fd/%d/%s", fd, name)}
	return net.ListenUnix(addr.Net, addr)
}
