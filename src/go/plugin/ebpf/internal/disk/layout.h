// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_DISK_LAYOUT_H
#define NETDATA_GO_EBPF_DISK_LAYOUT_H

#include "../latency/buckets.h"

enum {
    ND_DISK_MAX_DEVICES = 4096,
    ND_DISK_MAX_REQUESTS = 65536,
};

struct nd_disk_probe_config {
    unsigned int flush_sequence_mask;
    unsigned int stacking_mask;
};

struct nd_disk_snapshot {
    unsigned long long generation;
    unsigned long long sum_nanoseconds;
    unsigned long long dropped;
    unsigned long long buckets[ND_LATENCY_BUCKET_COUNT];
};

_Static_assert(sizeof(struct nd_disk_snapshot) == 216, "disk histogram value size");

#endif
