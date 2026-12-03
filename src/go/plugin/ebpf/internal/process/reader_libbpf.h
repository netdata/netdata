// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_READER_H
#define NETDATA_GO_EBPF_PROCESS_READER_H

#include <stdbool.h>
#include <stdint.h>
#include "counters.h"

struct nd_process_reader;

int nd_process_open(struct nd_process_reader **out, bool report_errors, const char **operation);
int nd_process_read(struct nd_process_reader *reader, uint64_t counts[ND_PROCESS_COUNTERS], uint32_t *failed_key);
void nd_process_close(struct nd_process_reader *reader);

#endif
