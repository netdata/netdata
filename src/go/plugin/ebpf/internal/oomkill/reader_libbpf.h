// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_OOMKILL_READER_H
#define NETDATA_GO_EBPF_OOMKILL_READER_H

#include "../process/scope_reader.h"

struct nd_oomkill_reader;

int nd_oomkill_validate_scoped_target(const char **operation);
int nd_oomkill_open(struct nd_oomkill_reader **out, bool scoped, bool witness,
                    const char **operation, bool *retry_without_witness);
int nd_oomkill_read(struct nd_oomkill_reader *reader, uint64_t *total);
int nd_oomkill_drain(struct nd_oomkill_reader *reader, struct nd_scope_batch *batch);
int nd_oomkill_set_witness_reader(struct nd_oomkill_reader *reader, uint32_t pidns, uint32_t tid);
void nd_oomkill_close(struct nd_oomkill_reader *reader);

#endif
