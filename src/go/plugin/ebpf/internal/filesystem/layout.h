// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_FILESYSTEM_LAYOUT_H
#define NETDATA_GO_EBPF_FILESYSTEM_LAYOUT_H

#include "../latency/buckets.h"

enum { ND_FILESYSTEM_SLOTS = 20 };

struct nd_filesystem_snapshot {
    unsigned long long sum_nanoseconds;
    unsigned long long buckets[ND_LATENCY_BUCKET_COUNT];
};

_Static_assert(sizeof(struct nd_filesystem_snapshot) == 200, "filesystem histogram value size");

#endif
