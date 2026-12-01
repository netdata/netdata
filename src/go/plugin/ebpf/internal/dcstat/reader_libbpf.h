// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_DCSTAT_READER_H
#define NETDATA_GO_DCSTAT_READER_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

// Keys in dcstat_global in the dcstat CO-RE object.
enum nd_dcstat_counter {
    ND_DCSTAT_REFERENCE = 0,
    ND_DCSTAT_SLOW,
    ND_DCSTAT_MISS,
    ND_DCSTAT_COUNTERS,
};

struct nd_dcstat_reader;

struct nd_dcstat_snapshot {
    uint64_t counters[ND_DCSTAT_COUNTERS];
};

enum {
    ND_DCSTAT_PID_MAX_ROWS = 32768,
    ND_DCSTAT_PID_BATCH_SIZE = 64,
};

// Value in the dc_pid_counts hash in the dcstat CO-RE object.
struct nd_dcstat_pid_counters {
    uint64_t reference;
    uint64_t slow_hit;
    uint64_t miss;
};

struct nd_dcstat_pid_entry {
    uint32_t pid;
    struct nd_dcstat_pid_counters counters;
};

struct nd_dcstat_pid_batch {
    struct nd_dcstat_pid_entry items[ND_DCSTAT_PID_BATCH_SIZE];
    size_t count;
    uint32_t key;
    const char *operation;
    bool done;
};

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids,
               int *events_fd, const char **operation);
int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key);
int nd_dcstat_read_pid_batch(struct nd_dcstat_reader *reader, uint32_t cursor, struct nd_dcstat_pid_batch *batch);
int nd_dcstat_read_pid(struct nd_dcstat_reader *reader, uint32_t pid, struct nd_dcstat_pid_counters *out);
int nd_dcstat_delete_pid(struct nd_dcstat_reader *reader, uint32_t pid);
void nd_dcstat_close(struct nd_dcstat_reader *reader);

#endif
