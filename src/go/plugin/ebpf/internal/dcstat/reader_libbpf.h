// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_DCSTAT_READER_H
#define NETDATA_GO_DCSTAT_READER_H

#include <stdbool.h>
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

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids,
                   int *events_fd, int *counts_fd, const char **operation);
int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key);
void nd_dcstat_close(struct nd_dcstat_reader *reader);

#endif
