// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_TCP_ORIGIN_H
#define NETDATA_GO_EBPF_TCP_ORIGIN_H

#include "tcp_cgroup.h"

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
    tcp_cgroup_name(kn->name, name);
}

#endif
