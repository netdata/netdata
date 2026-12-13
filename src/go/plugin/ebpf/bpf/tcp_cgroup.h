// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_TCP_CGROUP_H
#define NETDATA_GO_EBPF_TCP_CGROUP_H

struct kernfs_node {
    __u64 id;
    const char *name;
} __attribute__((preserve_access_index));
struct cgroup {
    struct kernfs_node *kn;
} __attribute__((preserve_access_index));

// The destination is zero-initialized by the caller.
static __always_inline void tcp_cgroup_name(const char *source, char (*name)[64])
{
    // The helper includes the NUL in its result. Read one extra byte to
    // distinguish a complete 63-byte leaf from a truncated longer name.
    char leaf[sizeof(*name) + 1] = {};
    long n = bpf_probe_read_kernel_str(leaf, sizeof(leaf), source);
    if (n > 0 && n <= (long)sizeof(*name))
        __builtin_memcpy(*name, leaf, sizeof(*name));
}

#endif
