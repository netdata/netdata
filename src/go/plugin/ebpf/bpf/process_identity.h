// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_IDENTITY_H
#define NETDATA_GO_EBPF_PROCESS_IDENTITY_H

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_tracing.h>
#include "../internal/process/counters.h"

struct ns_common {
    unsigned int inum;
} __attribute__((preserve_access_index));

struct pid_namespace {
    struct ns_common ns;
    unsigned int level;
} __attribute__((preserve_access_index));

struct upid {
    int nr;
    struct pid_namespace *ns;
} __attribute__((preserve_access_index));

struct pid {
    unsigned int level;
    struct upid numbers[];
} __attribute__((preserve_access_index));

struct kernfs_node {
    __u64 id;
} __attribute__((preserve_access_index));

struct cgroup {
    struct kernfs_node *kn;
    struct cgroup_root *root;
} __attribute__((preserve_access_index));

struct css_set {
    struct cgroup *dfl_cgrp;
} __attribute__((preserve_access_index));

struct task_struct {
    int pid;
    int tgid;
    __u64 start_boottime;
    __u64 self_exec_id;
    struct task_struct *group_leader;
    struct pid *thread_pid;
    struct css_set *cgroups;
    unsigned int in_execve : 1;
} __attribute__((preserve_access_index));

enum {
    PROCESS_ARRAY = 2,
    PROCESS_MAX_PID_NS_LEVEL = 32,
};

static __always_inline int process_group_identity(const struct task_struct *leader, struct nd_process_event *event)
{
    if (!leader || BPF_CORE_READ_INTO(&event->group_birth_ns, leader, start_boottime))
        return -1;

    // Older kernels used a 32-bit exec generation. Threads inherit their
    // group's generation and the execing thread increments it after de_thread.
    if (bpf_core_field_size(leader->self_exec_id) == sizeof(__u32)) {
        __u32 image;
        int status = BPF_CORE_READ_INTO(&image, leader, self_exec_id);
        if (!status)
            event->image_id = image;
        return status;
    }
    return BPF_CORE_READ_INTO(&event->image_id, leader, self_exec_id);
}

static __always_inline int process_identity(const struct task_struct *task, struct nd_process_event *event)
{
    return BPF_CORE_READ_INTO(&event->tgid, task, tgid) ||
           process_group_identity(BPF_CORE_READ(task, group_leader), event);
}

static __always_inline const struct upid *pid_at_level(const struct pid *pid, __u32 level)
{
    if (level > PROCESS_MAX_PID_NS_LEVEL)
        return 0;
    return (const void *)pid + bpf_core_field_offset(struct pid, numbers) +
           level * bpf_core_type_size(struct upid);
}

static __always_inline int process_exec_in_progress(const struct task_struct *leader)
{
    if (!bpf_core_field_exists(leader->in_execve))
        return 1;

    // The usual CO-RE bitfield macro discards the read status. A witness
    // must distinguish an unreadable flag from a settled exec generation.
    __u64 bits = 0;
    int status = bpf_probe_read_kernel(&bits, bpf_core_field_size(leader->in_execve),
                                       (const void *)leader + bpf_core_field_offset(leader->in_execve));
    if (status)
        return -1;
    bits <<= __builtin_preserve_field_info(leader->in_execve, BPF_FIELD_LSHIFT_U64);
    bits >>= __builtin_preserve_field_info(leader->in_execve, BPF_FIELD_RSHIFT_U64);
    return bits != 0;
}

static __always_inline int process_stable_image(const struct task_struct *subject, struct nd_process_event *event)
{
    struct task_struct *leader = BPF_CORE_READ(subject, group_leader);
    if (!leader)
        return -1;
    int exec = process_exec_in_progress(leader);
    if (exec)
        return exec;

    struct task_struct *after;
    if (BPF_CORE_READ_INTO(&event->tgid, subject, tgid) || process_group_identity(leader, event) ||
        BPF_CORE_READ_INTO(&after, subject, group_leader))
        return -1;

    return after != leader ? 1 : process_exec_in_progress(leader);
}

static __always_inline int process_proc_observation(const struct pid_namespace *proc_ns, const struct pid *subject_pid,
                                                    const struct task_struct *subject, void *filter_map, void *ring,
                                                    void *counts)
{
    __u32 filter_key = 0;
    __u64 *filter = bpf_map_lookup_elem(filter_map, &filter_key);
    __u64 expected = filter ? *(volatile __u64 *)filter : 0;
    if (!expected)
        return 0;

    struct task_struct *reader = bpf_get_current_task_btf();
    struct pid *reader_pid = BPF_CORE_READ(reader, thread_pid);
    if (!reader_pid)
        return 0;
    __u32 reader_level = BPF_CORE_READ(reader_pid, level);
    const struct upid *reader_upid = pid_at_level(reader_pid, reader_level);
    if (!reader_upid)
        return 0;
    __u32 reader_tid = BPF_CORE_READ(reader_upid, nr);
    if (reader_tid != (__u32)expected)
        return 0;
    __u32 reader_pidns = BPF_CORE_READ(reader_upid, ns, ns.inum);
    if (reader_pidns != expected >> 32)
        return 0;

    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = ND_PROCESS_EVENT_PROC_WITNESS,
        .reader_pidns = reader_pidns,
        .reader_tid = reader_tid,
    };
    __u32 proc_level = BPF_CORE_READ(proc_ns, level);
    const struct upid *subject_upid = pid_at_level(subject_pid, proc_level);
    if (!subject_upid || BPF_CORE_READ_INTO(&event.subject_pid, subject_upid, nr) ||
        !event.subject_pid) {
        count_event(counts, ND_PROCESS_WITNESS_LOSS);
        return 0;
    }
    int identity = process_stable_image(subject, &event);
    if (identity) {
        event.tgid = 0;
        event.group_birth_ns = 0;
        event.image_id = 0;
        if (identity < 0)
            count_event(counts, ND_PROCESS_WITNESS_LOSS);
    }
    if (bpf_ringbuf_output(ring, &event, sizeof(event), 0))
        count_event(counts, ND_PROCESS_WITNESS_LOSS);
    return 0;
}

#endif
