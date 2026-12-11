// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include "../internal/disk/layout.h"

struct gendisk {
    __u64 diskseq;
} __attribute__((preserve_access_index));

struct request_queue {
    struct gendisk *disk;
} __attribute__((preserve_access_index));

struct blk_mq_hw_ctx {
    unsigned long flags;
} __attribute__((preserve_access_index));

struct request {
    struct request_queue *q;
    struct gendisk *rq_disk;
    struct blk_mq_hw_ctx *mq_hctx;
    unsigned long deadline;
    unsigned int __data_len;
    unsigned int rq_flags;
    struct bio *bio;
    struct bio *biotail;
} __attribute__((preserve_access_index));

const volatile struct nd_disk_probe_config disk_config SEC(".rodata") = {};

struct nd_disk_request {
    __u64 started_ns;
    __u64 generation;
};

enum {
    DISK_BPF_MAP_TYPE_PERCPU_HASH = 5,
    DISK_BPF_MAP_TYPE_LRU_HASH = 9,
    DISK_BPF_F_NO_PREALLOC = 1U << 0,
};

struct {
    __uint(type, DISK_BPF_MAP_TYPE_PERCPU_HASH);
    __uint(max_entries, ND_DISK_MAX_DEVICES);
    __uint(map_flags, DISK_BPF_F_NO_PREALLOC);
    __type(key, __u64);
    __type(value, struct nd_disk_snapshot);
} disk_histograms SEC(".maps");

// Bound host-wide in-flight state even if the kernel releases a request
// without a completion event. Evicted starts surface as dropped completions.
struct {
    __uint(type, DISK_BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, ND_DISK_MAX_REQUESTS);
    __type(key, __u64);
    __type(value, struct nd_disk_request);
} disk_requests SEC(".maps");

static __always_inline struct nd_disk_snapshot *device_histogram(const struct request *rq)
{
    const struct gendisk *disk;
    if (bpf_core_field_exists(rq->rq_disk))
        disk = BPF_CORE_READ(rq, rq_disk);
    else
        disk = BPF_CORE_READ(rq, q, disk);
    if (!disk)
        return 0;

    // Both request layouts resolve to the whole disk even for partition I/O.
    // The global disk sequence distinguishes devices and their media changes.
    __u64 sequence;
    if (BPF_CORE_READ_INTO(&sequence, disk, diskseq) || !sequence)
        return 0;

    return bpf_map_lookup_elem(&disk_histograms, &sequence);
}

SEC("raw_tp/block_rq_issue")
int disk_issue(__u64 *ctx)
{
    __u64 request_key = ctx[0];
    const struct request *rq = (const struct request *)request_key;
    unsigned long deadline;
    if (BPF_CORE_READ_INTO(&deadline, rq, deadline))
        return 0;

    // blk-mq initializes deadline to zero for a fresh request and emits
    // block_rq_issue before blk_add_timer sets it. Requeue preserves it.
    // Even when a first issue was missed, a retry cannot rebase its latency.
    if (deadline)
        return 0;

    __u64 now = bpf_ktime_get_ns();
    struct nd_disk_snapshot *histogram = device_histogram(rq);
    if (!histogram) {
        // A new request may reuse a pointer left by an unobserved completion.
        bpf_map_delete_elem(&disk_requests, &request_key);
        return 0;
    }

    struct nd_disk_request start = {
        .started_ns = now,
        .generation = histogram->generation,
    };
    if (bpf_map_update_elem(&disk_requests, &request_key, &start, BPF_ANY))
        bpf_map_delete_elem(&disk_requests, &request_key);
    return 0;
}

static __always_inline int request_stacking(const struct request *rq)
{
    unsigned long flags;
    if (BPF_CORE_READ_INTO(&flags, rq, mq_hctx, flags))
        return -1;
    return (flags & disk_config.stacking_mask) != 0;
}

static __always_inline int record_completion(const struct request *rq, __u64 request_key)
{
    unsigned int flags;
    if (BPF_CORE_READ_INTO(&flags, rq, rq_flags))
        return 0;
    if (flags & disk_config.flush_sequence_mask) {
        const struct bio *tail;
        // A data-bearing flush request receives another completion after
        // blk_flush_restore_request clears RQF_FLUSH_SEQ. The dedicated
        // zero-length flush request has no biotail and completes here.
        if (BPF_CORE_READ_INTO(&tail, rq, biotail) || tail)
            return 0;
    }

    __u64 now = bpf_ktime_get_ns();
    struct nd_disk_snapshot *histogram = device_histogram(rq);
    struct nd_disk_request *start = bpf_map_lookup_elem(&disk_requests, &request_key);
    struct nd_disk_request saved = {};
    if (start) {
        saved = *start;
        // An eviction can recycle the value during the copy. A successful
        // deletion confirms that the request's entry was still present.
        if (bpf_map_delete_elem(&disk_requests, &request_key))
            saved.generation = 0;
    }
    if (!histogram)
        return 0;

    // A terminal error can be reported before a request is ever issued.
    unsigned long deadline;
    if (BPF_CORE_READ_INTO(&deadline, rq, deadline) || !deadline)
        return 0;

    if (saved.generation != histogram->generation || now < saved.started_ns) {
        __sync_fetch_and_add(&histogram->dropped, 1);
        return 0;
    }

    __u64 elapsed_ns = now - saved.started_ns;
    unsigned int bucket = nd_latency_bucket(elapsed_ns);
    if (bucket < ND_LATENCY_BUCKET_COUNT) {
        __sync_fetch_and_add(&histogram->sum_nanoseconds, elapsed_ns);
        __sync_fetch_and_add(&histogram->buckets[bucket], 1);
    }
    return 0;
}

SEC("raw_tp/block_rq_complete")
int disk_complete(__u64 *ctx)
{
    __u64 request_key = ctx[0];
    const struct request *rq = (const struct request *)request_key;
    unsigned int completed_bytes = ctx[2];
    unsigned int remaining_bytes;
    if (BPF_CORE_READ_INTO(&remaining_bytes, rq, __data_len))
        return 0;

    // The event runs before blk_update_request consumes bytes. Ordinary
    // requests without a bio are terminal, and batches pass all remaining
    // bytes. Stacked requests may report all bytes before they actually end.
    if (completed_bytes < remaining_bytes) {
        const struct bio *bio;
        if (BPF_CORE_READ_INTO(&bio, rq, bio) || bio)
            return 0;
    }

    if (request_stacking(rq) != 0)
        return 0;
    return record_completion(rq, request_key);
}

SEC("kprobe/blk_mq_end_request")
int disk_end_stacked_request(struct pt_regs *ctx)
{
    __u64 request_key = probe_first_argument(ctx);
    const struct request *rq = (const struct request *)request_key;
    // Request-based DM ends the original request here after the clone has
    // been released, or after deciding to fail it without a clone.
    if (request_stacking(rq) != 1)
        return 0;
    return record_completion(rq, request_key);
}

char LICENSE[] SEC("license") = "GPL";
