// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_COUNTERS_H
#define NETDATA_GO_EBPF_VFS_COUNTERS_H

enum nd_vfs_operation {
    ND_VFS_READ,
    ND_VFS_WRITE,
    ND_VFS_OPEN,
    ND_VFS_CREATE,
    ND_VFS_UNLINK,
    ND_VFS_FSYNC,
    ND_VFS_OPERATIONS,
};

struct nd_vfs_counts {
    unsigned long long calls;
    unsigned long long errors;
    unsigned long long bytes;
};

struct nd_vfs_sync_check {
    unsigned long long inode;
    unsigned int device;
    unsigned int hits;
};

#endif
