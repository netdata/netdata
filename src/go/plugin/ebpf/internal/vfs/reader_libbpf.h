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

int nd_vfs_check_sync(const char **operation);
int nd_vfs_open(struct nd_vfs_reader **out, bool scoped, bool witness, bool fsync,
                const char **operation, const char **target, int *fsync_attach_error,
                enum nd_vfs_open_failure *failure);
int nd_vfs_read(struct nd_vfs_reader *reader, struct nd_vfs_counts counts[ND_VFS_OPERATIONS],
                uint32_t *failed_key);
int nd_vfs_drain(struct nd_vfs_reader *reader, struct nd_scope_batch *batch);
int nd_vfs_set_witness_reader(struct nd_vfs_reader *reader, uint32_t pidns, uint32_t tid);
void nd_vfs_close(struct nd_vfs_reader *reader);

#endif
