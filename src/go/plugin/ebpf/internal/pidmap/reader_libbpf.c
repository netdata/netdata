// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/bpf.h>
#include <errno.h>

#include "reader_libbpf.h"

int nd_pid_map_read_batch(int fd, uint32_t cursor, struct nd_pid_map_batch *batch)
{
    batch->count = 0;
    batch->done = false;
    for (size_t i = 0; i < ND_PID_MAP_BATCH_SIZE; i++) {
        struct nd_pid_map_entry *item = &batch->items[i];
        batch->reading_value = false;
        batch->key = cursor;
        int status = bpf_map_get_next_key(fd, cursor ? &cursor : NULL, &item->pid);
        if (status == -ENOENT) {
            batch->done = true;
            break;
        }
        if (status)
            return status;

        cursor = item->pid;
        batch->reading_value = true;
        batch->key = cursor;
        status = nd_pid_map_read(fd, cursor, item->counters);
        // A missing value is an incomplete scan. Only get-next can signal completion.
        if (status)
            return status;
        batch->count++;
    }
    return 0;
}

int nd_pid_map_read(int fd, uint32_t pid, uint64_t *counters)
{
    return bpf_map_lookup_elem(fd, &pid, counters);
}

int nd_pid_map_delete(int fd, uint32_t pid)
{
    int status = bpf_map_delete_elem(fd, &pid);
    return status == -ENOENT ? 0 : status;
}
