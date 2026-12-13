// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SHM_READER_H
#define NETDATA_GO_EBPF_SHM_READER_H

#include "../process/scope_reader.h"
#include "counters.h"

struct nd_shm_reader;

int nd_shm_open(struct nd_shm_reader **out, bool scoped, bool witness, const char **operation);
int nd_shm_read(struct nd_shm_reader *reader, uint64_t counts[ND_SHM_COUNTERS], uint32_t *failed_key);
int nd_shm_read_scope_loss(struct nd_shm_reader *reader, struct nd_scope_loss *loss);
int nd_shm_drain(struct nd_shm_reader *reader, struct nd_scope_batch *batch);
int nd_shm_set_witness_reader(struct nd_shm_reader *reader, uint32_t pidns, uint32_t tid);
void nd_shm_close(struct nd_shm_reader *reader);

#endif
