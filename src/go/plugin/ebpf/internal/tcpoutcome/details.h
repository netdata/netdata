// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_TCP_DETAILS_H
#define NETDATA_GO_EBPF_TCP_DETAILS_H

#define ND_TCP_PERIOD_NS (900ULL * 1000000000)
#define ND_TCP_DETAIL_LIMIT 4096
#define ND_TCP_NAME_SIZE 64

// Two visible periods and a spare. Userspace reclaims expired keys while
// the kernel is filling a different bank. The epoch prevents stale matches
// even if collection was suspended for an entire rotation.
#define ND_TCP_BANKS 3
struct nd_tcp_key {
    __u64 epoch;
    __u64 cgroup;
    __u32 netns;
    __u16 port;
    unsigned char family;
    unsigned char outcome;
    unsigned char address[16];
};

struct nd_tcp_detail {
    __u64 count;
    __u64 first;
    __u64 last;
    char workload[ND_TCP_NAME_SIZE];
};

// Zero disables admission. After attachment the single gauge contains
// ND_TCP_ACTIVE plus the number of attempts still awaiting an outcome.
#define ND_TCP_ACTIVE 1ULL

// Publish period and count in one aligned word so a poll cannot assign
// an expired count to a new period. At 15 minutes, 24 bits cover 478
// years of uptime and 40 bits allow over a billion losses/s per CPU.
#define ND_TCP_LOSS_BITS 40
#define ND_TCP_LOSS_MASK ((1ULL << ND_TCP_LOSS_BITS) - 1)

struct nd_tcp_loss {
    __u64 unknown;
    __u64 omitted;
};

#endif
