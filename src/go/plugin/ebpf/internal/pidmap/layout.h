// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_MAP_LAYOUT_H
#define NETDATA_GO_EBPF_PID_MAP_LAYOUT_H

// Keep outcomes disjoint so each PID event updates a single 64-bit slot.
enum {
    ND_DCSTAT_PID_REFERENCE,
    ND_DCSTAT_PID_SLOW_HIT,
    ND_DCSTAT_PID_MISS,
    ND_DCSTAT_PID_COUNTERS,
};

enum {
    ND_FD_PID_OPEN_OK,
    ND_FD_PID_OPEN_ERR,
    ND_FD_PID_CLOSE_OK,
    ND_FD_PID_CLOSE_ERR,
    ND_FD_PID_COUNTERS,
};

enum {
    ND_PID_MAP_MAX_ROWS = 32768,
    ND_PID_MAP_MAX_COUNTERS = 4,
};

#endif
