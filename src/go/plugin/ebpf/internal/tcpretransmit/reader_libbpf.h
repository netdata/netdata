// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_RETRANSMIT_READER_H
#define NETDATA_EBPF_TCP_RETRANSMIT_READER_H

#include <stdint.h>
#include <linux/types.h>
#include "layout.h"

struct nd_rt_reader;

struct nd_rt_batch {
    struct nd_rt_key keys[ND_RT_SLOTS];
    struct nd_rt_detail values[ND_RT_SLOTS];
    uint32_t count;
};

int nd_rt_open(struct nd_rt_reader **out, const char **operation);
void nd_rt_close(struct nd_rt_reader *reader);
int nd_rt_activate(struct nd_rt_reader *reader);
int nd_rt_read(struct nd_rt_reader *reader, uint64_t counters[ND_RT_COUNTERS], uint32_t *failed);
int nd_rt_rotate(struct nd_rt_reader *reader, int *uncertain);
int nd_rt_drain(struct nd_rt_reader *reader, const struct nd_rt_batch **out);

#endif
