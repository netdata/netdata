// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_tracing.h>
#include "../internal/process/counters.h"

struct task_struct {
    int pid;
    int tgid;
} __attribute__((preserve_access_index));

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} process_counts SEC(".maps");

// The first wake also covers kernel workers created outside kernel_clone.
SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(process_start, const struct task_struct *task)
{
    int pid, tgid;
    if (BPF_CORE_READ_INTO(&pid, task, pid) || BPF_CORE_READ_INTO(&tgid, task, tgid))
        return 0;

    count_event(&process_counts, pid == tgid ? ND_PROCESS_START : ND_PROCESS_THREAD_START);
    return 0;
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

static __always_inline int count_failed_create(const struct pt_regs *regs, long result, unsigned int native_syscall)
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
    return 0;
}

#define FAILED_CREATE_PROBE(name, target, number) \
    SEC("fexit/" target)                         \
    int BPF_PROG(name, const struct pt_regs *regs, long result) \
    {                                           \
        return count_failed_create(regs, result, number); \
    }

#if defined(__TARGET_ARCH_x86)
FAILED_CREATE_PROBE(process_clone_failed, "__x64_sys_clone", 56)
FAILED_CREATE_PROBE(process_clone3_failed, "__x64_sys_clone3", 435)
FAILED_CREATE_PROBE(process_fork_failed, "__do_sys_fork", 57)
FAILED_CREATE_PROBE(process_vfork_failed, "__do_sys_vfork", 58)
#else
FAILED_CREATE_PROBE(process_clone_failed, "__arm64_sys_clone", 220)
FAILED_CREATE_PROBE(process_clone3_failed, "__arm64_sys_clone3", 435)
#endif

char LICENSE[] SEC("license") = "GPL";
