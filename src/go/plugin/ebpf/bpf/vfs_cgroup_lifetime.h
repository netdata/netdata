// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_CGROUP_LIFETIME_H
#define NETDATA_GO_EBPF_VFS_CGROUP_LIFETIME_H

struct work_struct {
    unsigned long data;
} __attribute__((preserve_access_index));

struct rcu_work {
    struct work_struct work;
} __attribute__((preserve_access_index));

struct cgroup_subsys_state {
    struct cgroup *cgroup;
    struct cgroup_subsys *ss;
    struct rcu_work destroy_rwork;
} __attribute__((preserve_access_index));

struct cgroup_root {
    int hierarchy_id;
} __attribute__((preserve_access_index));

// The cgroup release worker queues this callback after an RCU grace period.
// A non-sleepable VFS fexit holds RCU from before it samples the task's
// cgroup through its last map write, even if the task migrates in between.
SEC("fentry/css_free_rwork_fn")
int BPF_PROG(vfs_cgroup_free, const struct work_struct *work)
{
    const struct cgroup_subsys_state *css = (const void *)work -
        bpf_core_field_offset(struct cgroup_subsys_state, destroy_rwork.work);
    struct cgroup_subsys *subsystem;
    if (BPF_CORE_READ_INTO(&subsystem, css, ss) || subsystem)
        return 0;

    const struct cgroup *cgroup;
    int hierarchy;
    __u64 id;
    // Kernfs IDs are allocated separately for each hierarchy. The VFS
    // writer's bpf_get_current_cgroup_id() uses only the unified hierarchy.
    if (BPF_CORE_READ_INTO(&cgroup, css, cgroup) || !cgroup ||
        BPF_CORE_READ_INTO(&hierarchy, cgroup, root, hierarchy_id) || hierarchy != 0 ||
        BPF_CORE_READ_INTO(&id, cgroup, kn, id) || !id)
        return 0;

    struct nd_vfs_totals *totals = bpf_map_lookup_elem(&vfs_cg_counts, &id);
    if (totals)
        __sync_val_compare_and_swap(&totals->terminal_ns, 0, bpf_ktime_get_ns());
    return 0;
}

#endif
