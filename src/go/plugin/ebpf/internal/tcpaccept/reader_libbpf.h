// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_ACCEPT_READER_H
#define NETDATA_EBPF_TCP_ACCEPT_READER_H

#include <stdint.h>
#include <linux/types.h>
#include "layout.h"

struct nd_accept_reader;

struct nd_accept_batch {
    struct nd_accept_key keys[ND_ACCEPT_SLOTS];
    struct nd_accept_detail values[ND_ACCEPT_SLOTS];
    uint32_t count;
};

int nd_accept_open(struct nd_accept_reader **out, const char **operation);
void nd_accept_close(struct nd_accept_reader *reader);
int nd_accept_activate(struct nd_accept_reader *reader);
int nd_accept_read(struct nd_accept_reader *reader, uint64_t counters[ND_ACCEPT_COUNTERS], uint32_t *failed);
int nd_accept_rotate(struct nd_accept_reader *reader, int *uncertain);
int nd_accept_drain(struct nd_accept_reader *reader, const struct nd_accept_batch **out);

#endif
