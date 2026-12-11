// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_RETRANSMIT_LAYOUT_H
#define NETDATA_EBPF_TCP_RETRANSMIT_LAYOUT_H

#define ND_RT_GROUPS 1024
// The all-zero key is installed before a map becomes active. Its slot
// remains available even when every destination slot is occupied.
#define ND_RT_SLOTS (ND_RT_GROUPS + 1)

enum nd_rt_counter {
    ND_RT_GROUPED,
    ND_RT_UNATTRIBUTED,
    ND_RT_UNTRACKED,
    ND_RT_COUNTERS
};

struct nd_rt_key {
    __u64 cgroup;
    __u64 netns;
    unsigned char address[16];
    __u32 scope;
    __u16 port;
    __u16 family;
};

struct nd_rt_detail {
    __u64 count;
    char workload[64];
};

#endif
