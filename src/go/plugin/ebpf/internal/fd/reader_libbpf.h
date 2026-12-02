// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_FD_READER_H
#define NETDATA_GO_FD_READER_H

#include <stdbool.h>
#include <stdint.h>

// Keys in tbl_fd_global in the fd CO-RE object.
enum nd_fd_counter {
    ND_FD_OPEN = 0,
    ND_FD_OPEN_ERRORS,
    ND_FD_CLOSE,
    ND_FD_CLOSE_ERRORS,
    ND_FD_COUNTERS,
};

struct nd_fd_reader;

struct nd_fd_snapshot {
    uint64_t counters[ND_FD_COUNTERS];
};

int nd_fd_open(struct nd_fd_reader **out, const char *open_target, const char *close_target,
               const char *compat_close, bool collect_pids,
               int *events_fd, int *counts_fd, const char **operation);
int nd_fd_read(struct nd_fd_reader *reader, struct nd_fd_snapshot *out, uint32_t *failed_key);
void nd_fd_close(struct nd_fd_reader *reader);

#endif
