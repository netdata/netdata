// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_CACHESTAT_COUNTERS_H
#define NETDATA_GO_CACHESTAT_COUNTERS_H

// Keys in cstat_global for both page-cache objects.
enum nd_cachestat_counter {
    ND_CACHESTAT_ADDED = 0,
    ND_CACHESTAT_ACCESSED,
    ND_CACHESTAT_ACCOUNT_DIRTIED,
    ND_CACHESTAT_BUFFER_DIRTY,
    ND_CACHESTAT_COUNTERS,
};

#endif
