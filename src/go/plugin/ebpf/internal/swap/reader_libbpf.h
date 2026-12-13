// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SWAP_READER_H
#define NETDATA_GO_EBPF_SWAP_READER_H

#include "../process/scope_reader.h"
#include "counters.h"

struct nd_swap_reader;

int nd_swap_open(struct nd_swap_reader **out, bool scoped, bool witness, const char **operation,
                 const char **cgroup_unavailable);
int nd_swap_read(struct nd_swap_reader *reader, uint64_t counts[ND_SWAP_COUNTERS], uint32_t *failed_key);
int nd_swap_drain(struct nd_swap_reader *reader, struct nd_scope_batch *batch);
int nd_swap_set_witness_reader(struct nd_swap_reader *reader, uint32_t pidns, uint32_t tid);
void nd_swap_close(struct nd_swap_reader *reader);

#endif
