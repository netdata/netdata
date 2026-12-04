// SPDX-License-Identifier: GPL-3.0-or-later

#include "process_identity.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} process_counts SEC(".maps");

enum {
    PROCESS_TASK_STORAGE = 29,
    PROCESS_F_NO_PREALLOC = 1,
    PROCESS_STORAGE_CREATE = 1,
};

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} process_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_SCOPED_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} process_scoped_counts SEC(".maps");

struct process_exit_identity {
    __u64 group_birth_ns;
    __u64 image_id;
    __u64 cgroup_id;
    __u64 sequence;
    __u32 tgid;
    __u32 cpu;
};

struct {
    __uint(type, PROCESS_TASK_STORAGE);
    __uint(map_flags, PROCESS_F_NO_PREALLOC);
    __type(key, int);
    __type(value, struct process_exit_identity);
} process_exits SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} process_reader_filter SEC(".maps");

static __always_inline void process_cgroup(const struct task_struct *task, struct nd_process_event *event)
{
    if (bpf_core_field_exists(task->cgroups) &&
        BPF_CORE_READ_INTO(&event->cgroup_id, task, cgroups, dfl_cgrp, kn, id))
        count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
}

static __always_inline void emit_process_event(struct nd_process_event *event, __u32 loss_counter)
{
    if (bpf_ringbuf_output(&process_events, event, sizeof(*event), 0))
        count_event(&process_scoped_counts, loss_counter);
}

// The first wake also covers kernel workers created outside kernel_clone.
static __always_inline int process_start_event(const struct task_struct *task, int scoped)
{
    int pid, tgid;
    if (BPF_CORE_READ_INTO(&pid, task, pid) || BPF_CORE_READ_INTO(&tgid, task, tgid)) {
        if (scoped)
            count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
        return 0;
    }

    count_event(&process_counts, pid == tgid ? ND_PROCESS_START : ND_PROCESS_THREAD_START);
    if (scoped) {
        struct nd_process_event event = {
            .time_ns = bpf_ktime_get_ns(),
            .kind = pid == tgid ? ND_PROCESS_EVENT_START : ND_PROCESS_EVENT_THREAD_START,
            .tgid = tgid,
        };
        if (process_group_identity(BPF_CORE_READ(task, group_leader), &event))
            count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
        process_cgroup(task, &event);
        emit_process_event(&event, ND_PROCESS_SCOPE_LOSS);
    }
    return 0;
}

SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(process_start, const struct task_struct *task)
{
    return process_start_event(task, 0);
}

SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(process_scoped_start, const struct task_struct *task)
{
    return process_start_event(task, 1);
}

SEC("tp_btf/sched_process_exit")
int process_exit(__u64 *ctx)
{
    count_event(&process_counts, ND_PROCESS_EXIT);
    return 0;
}

SEC("tp_btf/sched_process_free")
int process_release(__u64 *ctx)
{
    count_event(&process_counts, ND_PROCESS_RELEASE);
    return 0;
}

SEC("tp_btf/sched_process_exit")
int BPF_PROG(process_scoped_exit, struct task_struct *task)
{
    count_event(&process_counts, ND_PROCESS_EXIT);
    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = ND_PROCESS_EVENT_EXIT,
    };
    if (process_identity(task, &event))
        count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
    process_cgroup(task, &event);

    __u32 sequence_key = ND_PROCESS_EXIT_SEQUENCE;
    __u64 *sequence = bpf_map_lookup_elem(&process_scoped_counts, &sequence_key);
    struct process_exit_identity *exit = bpf_task_storage_get(&process_exits, task, 0, PROCESS_STORAGE_CREATE);
    if (exit && sequence) {
        // Only publish a pairing key when the eventual release can return it.
        // A task exit cannot interrupt another task exit on the same CPU.
        event.exit_sequence = ++*sequence;
        event.exit_cpu = bpf_get_smp_processor_id();
        *exit = (struct process_exit_identity){
            .group_birth_ns = event.group_birth_ns,
            .image_id = event.image_id,
            .cgroup_id = event.cgroup_id,
            .sequence = event.exit_sequence,
            .tgid = event.tgid,
            .cpu = event.exit_cpu,
        };
    } else {
        count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
    }
    emit_process_event(&event, ND_PROCESS_SCOPE_LOSS);
    return 0;
}

SEC("tp_btf/sched_process_free")
int BPF_PROG(process_scoped_release, struct task_struct *task)
{
    count_event(&process_counts, ND_PROCESS_RELEASE);
    struct nd_process_event event = {};
    const struct process_exit_identity *exit = bpf_task_storage_get(&process_exits, task, 0, 0);
    if (exit) {
        event.group_birth_ns = exit->group_birth_ns;
        event.image_id = exit->image_id;
        event.cgroup_id = exit->cgroup_id;
        event.exit_sequence = exit->sequence;
        event.tgid = exit->tgid;
        event.exit_cpu = exit->cpu;
    } else {
        // Tasks already exiting at attachment have no exit record. Their
        // css_set remains pinned until the final put, even after reaping.
        process_cgroup(task, &event);
    }
    event.time_ns = bpf_ktime_get_ns();
    event.kind = ND_PROCESS_EVENT_RELEASE;
    emit_process_event(&event, ND_PROCESS_RELEASE_LOSS);
    return 0;
}

SEC("fentry/proc_tgid_stat")
int BPF_PROG(process_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    return process_proc_observation(proc_ns, subject_pid, subject, &process_reader_filter,
                                    &process_events, &process_scoped_counts);
}

// Linux internal restart results do not represent failed creation requests.
enum {
    ND_ERESTARTSYS = 512,
    ND_ERESTARTNOINTR = 513,
    ND_ERESTARTNOHAND = 514,
    ND_ERESTART_RESTARTBLOCK = 516,
};

struct pt_regs___process {
#if defined(__TARGET_ARCH_x86)
    unsigned long orig_ax;
#else
    unsigned long pstate;
#endif
} __attribute__((preserve_access_index));

static __always_inline int count_failed_create(const struct pt_regs *regs, long result,
                                               unsigned int native_syscall, int scoped)
{
    if (result >= 0 || result == -ND_ERESTARTSYS || result == -ND_ERESTARTNOINTR ||
        result == -ND_ERESTARTNOHAND || result == -ND_ERESTART_RESTARTBLOCK)
        return 0;

#if defined(__TARGET_ARCH_x86)
    // Native and IA32 fork/vfork may share a function body. The dispatcher's
    // low 32 bits also retain the x32 ABI bit, so match the native number.
    unsigned long number;
    if (BPF_CORE_READ_INTO(&number, (const struct pt_regs___process *)regs, orig_ax) ||
        (__u32)number != native_syscall)
        return 0;
#else
    // The AArch32 and AArch64 syscall tables share the clone3 wrapper.
    const unsigned long mode32 = 1UL << 4; // PSR_MODE32_BIT
    unsigned long pstate;
    if (BPF_CORE_READ_INTO(&pstate, (const struct pt_regs___process *)regs, pstate) || (pstate & mode32))
        return 0;
#endif

    count_event(&process_counts, ND_PROCESS_FAILED_CREATE);
    if (scoped) {
        struct task_struct *task = bpf_get_current_task_btf();
        struct nd_process_event event = {
            .time_ns = bpf_ktime_get_ns(),
            .kind = ND_PROCESS_EVENT_FAILED_CREATE,
        };
        if (process_identity(task, &event))
            count_event(&process_scoped_counts, ND_PROCESS_SCOPE_LOSS);
        process_cgroup(task, &event);
        emit_process_event(&event, ND_PROCESS_SCOPE_LOSS);
    }
    return 0;
}

#define FAILED_CREATE_PROBE(name, target, number, scoped)                                \
    SEC("fexit/" target)                                                                 \
    int BPF_PROG(name, const struct pt_regs *regs, long result)                           \
    {                                                                                   \
        return count_failed_create(regs, result, number, scoped);                         \
    }

#define FAILED_CREATE_PROBES(name, target, number)                 \
    FAILED_CREATE_PROBE(process_##name, target, number, 0)        \
    FAILED_CREATE_PROBE(process_scoped_##name, target, number, 1)

#if defined(__TARGET_ARCH_x86)
FAILED_CREATE_PROBES(clone_failed, "__x64_sys_clone", 56)
FAILED_CREATE_PROBES(clone3_failed, "__x64_sys_clone3", 435)
FAILED_CREATE_PROBES(fork_failed, "__do_sys_fork", 57)
FAILED_CREATE_PROBES(vfork_failed, "__do_sys_vfork", 58)
#else
FAILED_CREATE_PROBES(clone_failed, "__arm64_sys_clone", 220)
FAILED_CREATE_PROBES(clone3_failed, "__arm64_sys_clone3", 435)
#endif

char LICENSE[] SEC("license") = "GPL";
