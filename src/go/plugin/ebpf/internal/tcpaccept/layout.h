// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_ACCEPT_LAYOUT_H
#define NETDATA_EBPF_TCP_ACCEPT_LAYOUT_H

#define ND_ACCEPT_GROUPS 1024
// The all-zero key is installed before a map becomes active. Its slot
// remains available even when every listener slot is occupied.
#define ND_ACCEPT_SLOTS (ND_ACCEPT_GROUPS + 1)

enum nd_accept_counter {
    ND_ACCEPT_GROUPED,
    ND_ACCEPT_UNATTRIBUTED,
    ND_ACCEPT_ERRORS,
    ND_ACCEPT_COUNTERS
};

struct nd_accept_key {
    __u64 netns, listener;
};

struct nd_accept_detail {
    __u64 count;
    __u64 cgroup;
    unsigned char address[16];
    __u32 scope;
    __u16 port;
    __u16 family;
    char workload[64];
};

#endif
