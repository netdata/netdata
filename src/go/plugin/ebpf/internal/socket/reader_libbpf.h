// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SOCKET_READER_H
#define NETDATA_GO_EBPF_SOCKET_READER_H

#include <stdbool.h>
#include <stdint.h>

#include "counters.h"

struct nd_socket_reader;

struct nd_socket_snapshot {
    uint64_t counters[ND_SOCKET_COUNTERS];
};

int nd_socket_open(struct nd_socket_reader **out, bool collect_pids, int *counts_fd,
                   const char **operation, const char **target);
int nd_socket_refresh_targets(struct nd_socket_reader *reader, const char **target);
int nd_socket_read(struct nd_socket_reader *reader, struct nd_socket_snapshot *out, uint32_t *failed_key);
void nd_socket_close(struct nd_socket_reader *reader);

#endif
