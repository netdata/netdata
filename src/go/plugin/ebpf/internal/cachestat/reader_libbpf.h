// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_CACHESTAT_READER_H
#define NETDATA_GO_CACHESTAT_READER_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "counters.h"

#if defined(__x86_64__) || defined(__aarch64__)
#define ND_CACHESTAT_HAS_DIRECT_OBJECT 1
#else
#define ND_CACHESTAT_HAS_DIRECT_OBJECT 0
#endif

enum nd_cachestat_mode {
    ND_CACHESTAT_BASE_HOST,
    ND_CACHESTAT_BASE_PID,
    ND_CACHESTAT_DIRECT_HOST,
    ND_CACHESTAT_DIRECT_PID,
};

struct nd_cachestat_reader;

struct nd_cachestat_probe {
    const char *target;
    const char *program;
};

struct nd_cachestat_open_error {
    const char *operation;
    int probe_index;
};

struct nd_cachestat_snapshot {
    uint64_t counters[ND_CACHESTAT_COUNTERS];
};

struct nd_cachestat_pid_snapshot {
    uint32_t tid;
    uint32_t tgid;
    uint64_t created;
    char comm[16];
    struct nd_cachestat_snapshot snapshot;
};

struct nd_cachestat_pid_read {
    struct nd_cachestat_pid_snapshot *items;
    size_t count;
    const char *operation;
    uint32_t key;
};

int nd_cachestat_open(struct nd_cachestat_reader **out,
                     const struct nd_cachestat_probe probes[ND_CACHESTAT_COUNTERS],
                     enum nd_cachestat_mode mode,
                     int *counts_fd,
                     struct nd_cachestat_open_error *failure);
int nd_cachestat_read(struct nd_cachestat_reader *reader, struct nd_cachestat_snapshot *out, uint32_t *failed_key);
int nd_cachestat_read_pids(struct nd_cachestat_reader *reader, struct nd_cachestat_pid_read *result);
int nd_cachestat_delete_tid(struct nd_cachestat_reader *reader, uint32_t tid);
void nd_cachestat_close(struct nd_cachestat_reader *reader);

#endif
