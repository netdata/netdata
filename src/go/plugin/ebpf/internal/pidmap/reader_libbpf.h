// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_MAP_READER_H
#define NETDATA_GO_EBPF_PID_MAP_READER_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "layout.h"

enum { ND_PID_MAP_BATCH_SIZE = 64 };

struct nd_pid_map_entry {
    uint32_t pid;
    uint64_t counters[ND_PID_MAP_MAX_COUNTERS];
};

struct nd_pid_map_batch {
    struct nd_pid_map_entry items[ND_PID_MAP_BATCH_SIZE];
    size_t count;
    uint32_t key;
    bool reading_value;
    bool done;
};

int nd_pid_map_read_batch(int fd, uint32_t cursor, struct nd_pid_map_batch *batch);
int nd_pid_map_read(int fd, uint32_t pid, uint64_t *counters);
int nd_pid_map_delete(int fd, uint32_t pid);

#endif
