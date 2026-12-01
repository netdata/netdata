// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_DCSTAT_READER_H
#define NETDATA_GO_DCSTAT_READER_H

#include <stdbool.h>
#include <stdint.h>

// Keys in dcstat_global in the pinned ring-buffer CO-RE object.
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

enum { ND_DCSTAT_PID_BATCH_SIZE = 256 };

struct nd_dcstat_pid_event {
    uint64_t time;
    uint32_t tgid;
    uint8_t action;
};

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids, const char **operation);
int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key);
int nd_dcstat_read_pids(struct nd_dcstat_reader *reader, const struct nd_dcstat_pid_event **out);
void nd_dcstat_close(struct nd_dcstat_reader *reader);

#endif
