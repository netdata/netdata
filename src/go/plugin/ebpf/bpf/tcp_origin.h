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
static __always_inline void tcp_origin_name(__u64 id, char *name, __u32 size)
{
    const struct task_struct *task = bpf_get_current_task_btf();
    const struct kernfs_node *kn = task->cgroups->dfl_cgrp->kn;
    if (!kn || kn->id != id)
        return;
    long n = bpf_probe_read_kernel_str(name, size, kn->name);
    if (n <= 0 || n == size)
        name[0] = 0;
}

#endif
