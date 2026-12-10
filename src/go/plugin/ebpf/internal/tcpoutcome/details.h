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

struct nd_tcp_run {
    __u64 started;
    __u64 pending;
};

struct nd_tcp_loss {
    __u64 epoch;
    __u64 unknown;
    __u64 omitted;
};

#endif
