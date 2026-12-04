// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_TARGETS_H
#define NETDATA_GO_EBPF_VFS_TARGETS_H

// Kernel method, operation, scoped event, signed return width, return slots.
// vfs_create and vfs_unlink changed arity across kernels.
#define ND_VFS_TARGETS(FIXED, VARIABLE, OPTIONAL)                                        \
    FIXED(vfs_read, ND_VFS_READ, ND_PROCESS_EVENT_VFS_READ, 64, 4)                       \
    FIXED(vfs_write, ND_VFS_WRITE, ND_PROCESS_EVENT_VFS_WRITE, 64, 4)                    \
    FIXED(vfs_readv, ND_VFS_READ, ND_PROCESS_EVENT_VFS_READ, 64, 5)                      \
    FIXED(vfs_writev, ND_VFS_WRITE, ND_PROCESS_EVENT_VFS_WRITE, 64, 5)                   \
    FIXED(vfs_open, ND_VFS_OPEN, ND_PROCESS_EVENT_VFS_OPEN, 32, 2)                       \
    OPTIONAL(vfs_open_consume, ND_VFS_OPEN, ND_PROCESS_EVENT_VFS_OPEN, 32, 2)            \
    VARIABLE(vfs_create, ND_VFS_CREATE, ND_PROCESS_EVENT_VFS_CREATE, 32, 4, 5)           \
    VARIABLE(vfs_unlink, ND_VFS_UNLINK, ND_PROCESS_EVENT_VFS_UNLINK, 32, 3, 4)           \
    FIXED(vfs_fsync_range, ND_VFS_FSYNC, ND_PROCESS_EVENT_VFS_FSYNC, 32, 4)

#endif
