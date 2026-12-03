// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_READER_H
#define NETDATA_GO_EBPF_PROCESS_READER_H

#include <stdbool.h>
#include <stdint.h>
#include "counters.h"

struct nd_process_reader;

int nd_process_open(struct nd_process_reader **out, bool report_errors, bool scoped, bool witness,
                    const char **operation);
int nd_process_read(struct nd_process_reader *reader, uint64_t counts[ND_PROCESS_COUNTERS], uint32_t *failed_key);
int nd_process_drain(struct nd_process_reader *reader, const struct nd_process_event **events,
                     uint64_t *loss, uint64_t *release_loss, uint64_t *witness_loss,
                     uint64_t *produced, uint64_t *consumed, bool *more);
int nd_process_set_witness_reader(struct nd_process_reader *reader, uint32_t pidns, uint32_t tid);
void nd_process_close(struct nd_process_reader *reader);

enum { ND_PROCESS_BATCH_SIZE = 256 };

#endif
