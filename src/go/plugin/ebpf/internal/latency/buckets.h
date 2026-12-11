// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_LATENCY_BUCKETS_H
#define NETDATA_GO_EBPF_LATENCY_BUCKETS_H

enum { ND_LATENCY_BUCKET_COUNT = 24 };

static inline unsigned int nd_latency_bucket(unsigned long long elapsed_ns)
{
    unsigned int bucket = 0;
    // Find the first inclusive bound that contains elapsed_ns. Keep the
    // comparison in nanoseconds so that 2 us + 1 ns goes in the 4 us bucket.
    for (unsigned int step = 16; step; step >>= 1) {
        unsigned int next = bucket + step;
        if (next < ND_LATENCY_BUCKET_COUNT && elapsed_ns > (1000ULL << next))
            bucket = next;
    }
    return bucket;
}

#endif
