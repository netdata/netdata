// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include "../internal/mdflush/layout.h"

// Libbpf relocates the enum value to the running kernel's preflush bit.
enum req_flag_bits { __REQ_PREFLUSH = 18 };

struct gendisk {
    int major;
    int first_minor;
} __attribute__((preserve_access_index));

struct block_device {
    struct gendisk *bd_disk;
} __attribute__((preserve_access_index));

struct bio {
    __u32 bi_opf;
    struct block_device *bi_bdev;
    struct gendisk *bi_disk;
} __attribute__((preserve_access_index));

enum { MDFLUSH_BPF_F_NO_PREALLOC = 1U << 0 };

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_MDFLUSH_MAX_DEVICES);
    __uint(map_flags, MDFLUSH_BPF_F_NO_PREALLOC);
    __type(key, struct nd_mdflush_device);
    __type(value, __u64);
} mdflush_counts SEC(".maps");

static __always_inline int count_preflush(const struct bio *bio)
{
    __u32 flags = BPF_CORE_READ(bio, bi_opf);
    if (!(flags & (1U << bpf_core_enum_value(enum req_flag_bits, __REQ_PREFLUSH))))
        return 0;

    // Both forms resolve to the whole disk, including when a partition was addressed.
    const struct gendisk *disk;
    if (bpf_core_field_exists(bio->bi_bdev))
        disk = BPF_CORE_READ(bio, bi_bdev, bd_disk);
    else
        disk = BPF_CORE_READ(bio, bi_disk);
    if (!disk)
        return 0;

    struct nd_mdflush_device key;
    if (BPF_CORE_READ_INTO(&key.major, disk, major) ||
        BPF_CORE_READ_INTO(&key.minor, disk, first_minor))
        return 0;

    __u64 *count = bpf_map_lookup_elem(&mdflush_counts, &key);
    if (count)
        __sync_fetch_and_add(count, 1);
    return 0;
}

SEC("kprobe")
int mdflush_submit(struct pt_regs *ctx)
{
    return count_preflush((const struct bio *)probe_first_argument(ctx));
}

SEC("kprobe")
int mdflush_make_request(struct pt_regs *ctx)
{
    return count_preflush((const struct bio *)probe_second_argument(ctx));
}

char LICENSE[] SEC("license") = "GPL";
