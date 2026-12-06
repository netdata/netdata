// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_COUNTERS_H
#define NETDATA_GO_EBPF_VFS_COUNTERS_H

#include "../process/counters.h"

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

enum {
    ND_VFS_MAX_CGROUPS = 4096,
    ND_VFS_MAX_APPS = 16384,
};

enum nd_vfs_scope_counter {
    ND_VFS_CGROUP_INSERT_FAILURE,
    ND_VFS_APP_INSERT_FAILURE,
    ND_VFS_UNSTABLE_APP,
    ND_VFS_WITNESS_LOSS,
    ND_VFS_IMAGE_LIFETIME_FAILURE,
    ND_VFS_SCOPE_COUNTERS,
};

struct nd_vfs_image {
    unsigned long long group_birth_ns;
    unsigned long long image_id;
    unsigned int tgid;
    unsigned int reserved;
};

struct nd_vfs_totals {
    unsigned long long started;
    struct nd_vfs_counts operations[ND_VFS_OPERATIONS];
    unsigned long long last_ns;
    unsigned long long completed;
    unsigned long long terminal_ns;
};

struct nd_vfs_witness {
    struct nd_process_event event;
    struct nd_vfs_counts operations[ND_VFS_OPERATIONS];
    unsigned long long counts_valid;
};

struct nd_vfs_sync_check {
    unsigned long long inode;
    unsigned int device;
    unsigned int hits;
};

#endif
