// SPDX-License-Identifier: GPL-3.0-or-later

#include "process_identity.h"
#include "../internal/oomkill/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_OOMKILL_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} oomkill_counts SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} oomkill_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_SCOPE_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} oomkill_scoped_counts SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} oomkill_reader_filter SEC(".maps");

// Host counting works with both the PID-only and task-bearing signatures.
SEC("raw_tp/mark_victim")
int oomkill_mark_victim(__u64 *ctx)
{
    count_event(&oomkill_counts, ND_OOMKILL_VICTIM);
    return 0;
}

SEC("tp_btf/mark_victim")
int BPF_PROG(oomkill_scoped_mark_victim, const struct task_struct *victim)
{
    count_event(&oomkill_counts, ND_OOMKILL_VICTIM);
    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = ND_PROCESS_EVENT_OOM_VICTIM,
    };

    // The tracepoint can run in a different task and cgroup than the victim.
    if (bpf_core_field_exists(victim->cgroups) &&
        BPF_CORE_READ_INTO(&event.cgroup_id, victim, cgroups, dfl_cgrp, kn, id)) {
        event.cgroup_id = 0;
        count_event(&oomkill_scoped_counts, ND_PROCESS_SCOPE_LOSS);
    }

    if (process_stable_image(victim, &event)) {
        event.tgid = 0;
        event.group_birth_ns = 0;
        event.image_id = 0;
    }
    if (bpf_ringbuf_output(&oomkill_events, &event, sizeof(event), 0))
        count_event(&oomkill_scoped_counts, ND_PROCESS_SCOPE_LOSS);
    return 0;
}

SEC("fentry/proc_tgid_stat")
int BPF_PROG(oomkill_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    return process_proc_observation(proc_ns, subject_pid, subject, &oomkill_reader_filter,
                                    &oomkill_events, &oomkill_scoped_counts);
}

char LICENSE[] SEC("license") = "GPL";
