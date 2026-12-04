// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_DISK_LAYOUT_H
#define NETDATA_GO_EBPF_DISK_LAYOUT_H

enum {
    ND_DISK_BUCKET_COUNT = 24,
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
    unsigned long long buckets[ND_DISK_BUCKET_COUNT];
};

_Static_assert(sizeof(struct nd_disk_snapshot) == 216, "disk histogram value size");

static inline unsigned int nd_disk_bucket(unsigned long long elapsed_ns)
{
    unsigned int bucket = 0;
    // Find the first inclusive bound that contains elapsed_ns. Keep the
    // comparison in nanoseconds so that 2 us + 1 ns goes in the 4 us bucket.
    for (unsigned int step = 16; step; step >>= 1) {
        unsigned int next = bucket + step;
        if (next < ND_DISK_BUCKET_COUNT && elapsed_ns > (1000ULL << next))
            bucket = next;
    }
    return bucket;
}

#endif
