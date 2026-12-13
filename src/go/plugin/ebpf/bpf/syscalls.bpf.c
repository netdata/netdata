// SPDX-License-Identifier: GPL-3.0-or-later
// Syscall entry and negative-return counters follow netdata/ebpf-co-re v1.8.0.3.

#include "probe.h"
#include <bpf/bpf_tracing.h>
#include "../internal/syscalls/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_SYSCALL_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} syscall_counts SEC(".maps");

#define COUNT_CALL(name, key)                           \
    SEC("ksyscall/" #name)                              \
    int enter_##name(struct pt_regs *ctx)               \
    {                                                   \
        count_event(&syscall_counts, key);              \
        return 0;                                       \
    }

COUNT_CALL(mount, ND_MOUNT)
COUNT_CALL(umount, ND_UMOUNT)
COUNT_CALL(sync, ND_SYNC)
COUNT_CALL(syncfs, ND_SYNCFS)
COUNT_CALL(msync, ND_MSYNC)
COUNT_CALL(fsync, ND_FSYNC)
COUNT_CALL(fdatasync, ND_FDATASYNC)
COUNT_CALL(sync_file_range, ND_SYNC_FILE_RANGE)

// Native syscall wrappers take one pt_regs argument and return a signed long.
#if defined(__TARGET_ARCH_x86)
#define SYSCALL_PREFIX "__x64_sys_"
#else
#define SYSCALL_PREFIX "__arm64_sys_"
#endif

SEC("fexit/" SYSCALL_PREFIX "mount")
int BPF_PROG(exit_mount, const struct pt_regs *regs, long result)
{
    if (result < 0)
        count_event(&syscall_counts, ND_MOUNT_ERRORS);
    return 0;
}

SEC("fexit/" SYSCALL_PREFIX "umount")
int BPF_PROG(exit_umount, const struct pt_regs *regs, long result)
{
    if (result < 0)
        count_event(&syscall_counts, ND_UMOUNT_ERRORS);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
