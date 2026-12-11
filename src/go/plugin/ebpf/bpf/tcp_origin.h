// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_TCP_ORIGIN_H
#define NETDATA_GO_EBPF_TCP_ORIGIN_H

struct kernfs_node {
    __u64 id;
    const char *name;
} __attribute__((preserve_access_index));
struct cgroup {
    struct kernfs_node *kn;
} __attribute__((preserve_access_index));
struct css_set {
    struct cgroup *dfl_cgrp;
} __attribute__((preserve_access_index));
struct task_struct {
    struct css_set *cgroups;
} __attribute__((preserve_access_index));

// An initiating task can move or exit before transport completion. Copy a
// verified leaf name at entry. A truncated name is not a reliable identity.
static __always_inline void tcp_origin_name(__u64 id, char (*name)[64])
{
    const struct task_struct *task = bpf_get_current_task_btf();
    const struct kernfs_node *kn = task->cgroups->dfl_cgrp->kn;
    if (!kn || kn->id != id)
        return;
    // The helper includes the NUL in its result. Read one extra byte to
    // distinguish a complete 63-byte leaf from a truncated longer name.
    char leaf[sizeof(*name) + 1] = {};
    long n = bpf_probe_read_kernel_str(leaf, sizeof(leaf), kn->name);
    if (n > 0 && n <= (long)sizeof(*name))
        __builtin_memcpy(*name, leaf, sizeof(*name));
}

#endif
