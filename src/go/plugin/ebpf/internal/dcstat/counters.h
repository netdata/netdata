// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_DCSTAT_COUNTERS_H
#define NETDATA_GO_DCSTAT_COUNTERS_H

// Keys in the native dcstat_global per-CPU array.
enum nd_dcstat_counter {
    ND_DCSTAT_REFERENCE = 0,
    ND_DCSTAT_SLOW,
    ND_DCSTAT_MISS,
    ND_DCSTAT_RING_DROPS,
    ND_DCSTAT_COUNTERS,
};

#endif
