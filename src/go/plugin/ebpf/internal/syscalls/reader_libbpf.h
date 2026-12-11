// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_SYSCALL_READER_H
#define NETDATA_GO_SYSCALL_READER_H

#include <stdint.h>
#include "counters.h"

struct nd_syscall_reader;

int nd_syscall_open(struct nd_syscall_reader **out, uint32_t wanted, uint32_t *attached, const char **operation);
int nd_syscall_read(struct nd_syscall_reader *reader, uint64_t counts[ND_SYSCALL_COUNTERS], uint32_t *failed_key);
void nd_syscall_close(struct nd_syscall_reader *reader);

#endif
