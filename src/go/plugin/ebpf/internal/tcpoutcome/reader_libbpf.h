// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_OUTCOME_READER_H
#define NETDATA_EBPF_TCP_OUTCOME_READER_H

#include <stdint.h>
#include <linux/types.h>
#include "details.h"
#include "counters.h"

struct nd_tcp_reader;

struct nd_tcp_row {
    struct nd_tcp_key key;
    struct nd_tcp_detail detail;
};

struct nd_tcp_sample {
    uint64_t epoch, started, pending, unknown, omitted;
    uint32_t count;
    const struct nd_tcp_row *rows;
};

int nd_tcp_recent(struct nd_tcp_reader *reader, uint64_t epoch, struct nd_tcp_sample *out);

int nd_tcp_open(struct nd_tcp_reader **out, const char **operation);
int nd_tcp_read(struct nd_tcp_reader *reader, uint64_t counters[ND_TCP_COUNTERS], uint32_t *failed_key);
void nd_tcp_close(struct nd_tcp_reader *reader);

#endif
