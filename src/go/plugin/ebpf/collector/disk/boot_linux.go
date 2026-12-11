// SPDX-License-Identifier: GPL-3.0-or-later

package disk

import (
	"bytes"
	"errors"
	"io"
	"os"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func kernelBootID() (string, error) {
	const dir = "/proc/sys/kernel/random"
	root, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	// A container can bind its own UUID over boot_id. Device sequences belong
	// to the running kernel, so both identities must come from that kernel.
	fd, err := unix.Openat2(int(root.Fd()), "boot_id", &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return "", &os.PathError{Op: "open", Path: dir + "/boot_id", Err: err}
	}
	f := os.NewFile(uintptr(fd), dir+"/boot_id")
	defer f.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return "", err
	}
	if fs.Type != unix.PROC_SUPER_MAGIC {
		return "", errors.New("boot_id must come from the kernel procfs")
	}
	data, err := io.ReadAll(io.LimitReader(f, 38))
	if err != nil {
		return "", err
	}
	id, err := uuid.ParseBytes(bytes.TrimSuffix(data, []byte("\n")))
	if err != nil || len(data) != 37 || id == uuid.Nil {
		return "", errors.New("invalid kernel boot UUID")
	}
	return id.String(), nil
}
