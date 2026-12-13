// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"encoding/binary"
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
	if (st.Uid != uid && st.Uid != 0) || st.Mode&0o002 != 0 {
		return nil, fmt.Errorf("unsafe owner or permissions on Netdata run directory %q", run)
	}
	if st.Mode&0o020 != 0 {
		if err := checkScopeGroupWriters(parent, st.Gid); err != nil {
			return nil, fmt.Errorf("unsafe owner or permissions on Netdata run directory %q: %w", run, err)
		}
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

// With a POSIX access ACL the group mode bits are its mask. An unrelated
// named user or group can have effective write access even on a 0775 directory.
func checkScopeGroupWriters(fd int, ownerGroup uint32) error {
	const attr = "system.posix_acl_access"
	gid := uint32(os.Getgid())
	n, err := unix.Fgetxattr(fd, attr, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		if ownerGroup != gid {
			return errors.New("writable by another group")
		}
		return nil
	}
	if err != nil {
		return err
	}
	acl := make([]byte, n)
	n, err = unix.Fgetxattr(fd, attr, acl)
	if err != nil {
		return err
	}
	// Linux uapi/linux/posix_acl_xattr.h: version 2, then 8-byte entries.
	if n < 4 || n > len(acl) || (n-4)%8 != 0 || binary.LittleEndian.Uint32(acl) != 2 {
		return errors.New("unrecognized directory ACL")
	}
	for row := acl[4:n]; len(row) != 0; row = row[8:] {
		if binary.LittleEndian.Uint16(row[2:])&2 == 0 {
			continue
		}
		id := binary.LittleEndian.Uint32(row[4:])
		switch binary.LittleEndian.Uint16(row) {
		case 2: // ACL_USER
			if id != 0 && id != uint32(os.Getuid()) {
				return fmt.Errorf("ACL grants write to uid %d", id)
			}
		case 4: // ACL_GROUP_OBJ
			if ownerGroup != gid {
				return fmt.Errorf("ACL grants write to owning gid %d", ownerGroup)
			}
		case 8: // ACL_GROUP
			if id != gid {
				return fmt.Errorf("ACL grants write to gid %d", id)
			}
		}
	}
	return nil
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
