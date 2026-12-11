// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_READER_H
#define NETDATA_GO_EBPF_VFS_READER_H

#include "../process/scope_reader.h"
#include "counters.h"

struct nd_vfs_reader;

enum nd_vfs_open_failure {
    ND_VFS_OPEN_SHARED,
    ND_VFS_OPEN_PROGRAM_LOAD,
    ND_VFS_OPEN_WITNESS,
};

struct nd_vfs_witness_batch {
    const struct nd_vfs_witness *records;
    uint64_t loss;
    uint64_t produced;
    uint64_t consumed;
};

enum { ND_VFS_READ_BATCH = 64 };

struct nd_vfs_sample {
    struct nd_vfs_counts operations[ND_VFS_OPERATIONS];
    uint64_t last_ns;
    uint64_t terminal_ns;
    bool valid;
};

struct nd_vfs_cgroup_sample {
    uint64_t key;
    struct nd_vfs_sample sample;
};

struct nd_vfs_app_sample {
    struct nd_vfs_image key;
    struct nd_vfs_sample sample;
};

int nd_vfs_check_sync(const char **operation);
int nd_vfs_open(struct nd_vfs_reader **out, bool scoped, bool witness, bool fsync,
                const char **operation, const char **target, int *fsync_attach_error,
                enum nd_vfs_open_failure *failure);
int nd_vfs_read(struct nd_vfs_reader *reader, struct nd_vfs_counts counts[ND_VFS_OPERATIONS],
                uint32_t *failed_key);
int nd_vfs_drain(struct nd_vfs_reader *reader, struct nd_vfs_witness_batch *batch);
int nd_vfs_read_apps(struct nd_vfs_reader *reader, const struct nd_vfs_image *previous,
                      struct nd_vfs_app_sample samples[ND_VFS_READ_BATCH]);
int nd_vfs_read_cgroups(struct nd_vfs_reader *reader, const uint64_t *previous,
                         struct nd_vfs_cgroup_sample samples[ND_VFS_READ_BATCH]);
int nd_vfs_terminal_apps(struct nd_vfs_reader *reader, const uint32_t *previous_bucket, uint32_t *next_bucket,
                         struct nd_vfs_app_sample samples[ND_VFS_READ_BATCH], uint32_t *matched);
int nd_vfs_delete_app(struct nd_vfs_reader *reader, const struct nd_vfs_image *key);
int nd_vfs_delete_cgroup(struct nd_vfs_reader *reader, uint64_t key);
int nd_vfs_read_failures(struct nd_vfs_reader *reader, uint64_t totals[ND_VFS_SCOPE_COUNTERS], uint64_t *missed);
int nd_vfs_set_witness_reader(struct nd_vfs_reader *reader, uint32_t pidns, uint32_t tid);
void nd_vfs_close(struct nd_vfs_reader *reader);

#endif
