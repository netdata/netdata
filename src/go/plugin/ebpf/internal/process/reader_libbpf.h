// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_READER_H
#define NETDATA_GO_EBPF_PROCESS_READER_H

#include <stdbool.h>
#include <stdint.h>
#include "scope_reader.h"

struct nd_process_reader;

int nd_process_open(struct nd_process_reader **out, bool report_errors, bool scoped, bool witness,
                    const char **operation);
int nd_process_read(struct nd_process_reader *reader, uint64_t counts[ND_PROCESS_COUNTERS], uint32_t *failed_key);
int nd_process_read_scope_loss(struct nd_process_reader *reader, struct nd_scope_loss *loss);
int nd_process_drain(struct nd_process_reader *reader, struct nd_scope_batch *batch);
int nd_process_set_witness_reader(struct nd_process_reader *reader, uint32_t pidns, uint32_t tid);
void nd_process_close(struct nd_process_reader *reader);

#endif
