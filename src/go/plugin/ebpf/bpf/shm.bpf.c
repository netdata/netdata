// SPDX-License-Identifier: GPL-3.0-or-later

#include "process_identity.h"
#include "../internal/shm/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_SHM_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} shm_counts SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} shm_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_SCOPE_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} shm_scoped_counts SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} shm_reader_filter SEC(".maps");

#if defined(__TARGET_ARCH_x86)
#define SHM_SYSCALL_PREFIX "__x64_sys_"
struct pt_regs___shm {
    unsigned long orig_ax;
} __attribute__((preserve_access_index));

static __always_inline int shm_native_abi(const struct pt_regs___shm *regs)
{
    // The x32 table uses the same wrappers. Distinguish it by the syscall number.
    const unsigned long x32_syscall_bit = 0x40000000UL;
    unsigned long number;
    return !BPF_CORE_READ_INTO(&number, regs, orig_ax) && !(number & x32_syscall_bit);
}
#else
#define SHM_SYSCALL_PREFIX "__arm64_sys_"
struct pt_regs___shm {
    unsigned long pstate;
} __attribute__((preserve_access_index));

static __always_inline int shm_native_abi(const struct pt_regs___shm *regs)
{
    // AArch32 uses the same wrappers for shmget and shmdt.
    const unsigned long mode32 = 1UL << 4; // PSR_MODE32_BIT
    unsigned long pstate;
    return !BPF_CORE_READ_INTO(&pstate, regs, pstate) && !(pstate & mode32);
}
#endif

static __always_inline void shm_emit(__u32 kind)
{
    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = kind,
    };
    // Both the unified cgroup helper and this field require CONFIG_CGROUPS.
    if (bpf_core_field_exists(((struct task_struct *)0)->cgroups))
        event.cgroup_id = bpf_get_current_cgroup_id();

    // An unsettled executable invalidates the app identity alone.
    if (process_stable_image(bpf_get_current_task_btf(), &event)) {
        event.tgid = 0;
        event.group_birth_ns = 0;
        event.image_id = 0;
    }
    if (bpf_ringbuf_output(&shm_events, &event, sizeof(event), 0))
        count_event(&shm_scoped_counts, ND_PROCESS_SCOPE_LOSS);
}

static __always_inline int shm_enter(const struct pt_regs *ctx, __u32 counter, __u32 kind, int scoped)
{
    // These wrappers take the syscall register frame as their first argument.
    const struct pt_regs___shm *regs = (const struct pt_regs___shm *)probe_first_argument(ctx);
    if (shm_native_abi(regs)) {
        count_event(&shm_counts, counter);
        if (scoped)
            shm_emit(kind);
    }
    return 0;
}

#define SHM_PROBES(name, counter, kind)                                 \
    SEC("kprobe/" SHM_SYSCALL_PREFIX #name)                              \
    int shm_##name(struct pt_regs *ctx)                                \
    {                                                                  \
        return shm_enter(ctx, counter, kind, 0);                       \
    }                                                                  \
                                                                       \
    SEC("kprobe/" SHM_SYSCALL_PREFIX #name)                              \
    int shm_scoped_##name(struct pt_regs *ctx)                          \
    {                                                                  \
        return shm_enter(ctx, counter, kind, 1);                       \
    }

SHM_PROBES(shmget, ND_SHM_GET, ND_PROCESS_EVENT_SHM_GET)
SHM_PROBES(shmat, ND_SHM_AT, ND_PROCESS_EVENT_SHM_AT)
SHM_PROBES(shmdt, ND_SHM_DT, ND_PROCESS_EVENT_SHM_DT)
SHM_PROBES(shmctl, ND_SHM_CTL, ND_PROCESS_EVENT_SHM_CTL)

SEC("fentry/proc_tgid_stat")
int BPF_PROG(shm_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    return process_proc_observation(proc_ns, subject_pid, subject, &shm_reader_filter,
                                    &shm_events, &shm_scoped_counts);
}

char LICENSE[] SEC("license") = "GPL";
