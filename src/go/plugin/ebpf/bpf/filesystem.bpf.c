// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include "../internal/filesystem/layout.h"

enum {
    ND_BPF_MAP_TYPE_TASK_STORAGE = 29,
    ND_BPF_F_NO_PREALLOC = 1U << 0,
    ND_BPF_LOCAL_STORAGE_GET_F_CREATE = 1U << 0,
    ND_FILESYSTEM_STACK_CAPACITY = 8,
};

struct nd_filesystem_starts {
    __u32 count;
    __u32 next;
    __u64 timestamps[ND_FILESYSTEM_STACK_CAPACITY];
};

const volatile __u32 filesystem_slot SEC(".rodata") = 0;

// Each target uses a private object and task-storage map. Its entry and
// exit share this state, including when a task resumes on a different CPU.
struct {
    __uint(type, ND_BPF_MAP_TYPE_TASK_STORAGE);
    __uint(map_flags, ND_BPF_F_NO_PREALLOC);
    __type(key, int);
    __type(value, struct nd_filesystem_starts);
} fs_starts SEC(".maps");

// All target objects share the job's cumulative output map. Targets that
// represent the same operation can contribute to one slot.
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_FILESYSTEM_SLOTS);
    __type(key, __u32);
    __type(value, struct nd_filesystem_snapshot);
} fs_histograms SEC(".maps");

SEC("fentry")
int fs_enter(void *ctx)
{
    struct task_struct *task = bpf_get_current_task_btf();
    struct nd_filesystem_starts *starts = bpf_task_storage_get(&fs_starts, task, 0,
                                                              ND_BPF_LOCAL_STORAGE_GET_F_CREATE);
    if (!starts)
        return 0;

    const __u32 mask = ND_FILESYSTEM_STACK_CAPACITY - 1;
    const __u32 next = starts->next & mask;
    starts->timestamps[next] = bpf_ktime_get_ns();
    starts->next = (next + 1) & mask;
    // Evict the oldest start when full. A retired trampoline can skip an
    // in-flight exit, but an abandoned start must never suppress new calls.
    if (starts->count < ND_FILESYSTEM_STACK_CAPACITY)
        starts->count++;
    return 0;
}

SEC("fexit")
int fs_leave(void *ctx)
{
    const __u64 now = bpf_ktime_get_ns();
    struct task_struct *task = bpf_get_current_task_btf();
    struct nd_filesystem_starts *starts = bpf_task_storage_get(&fs_starts, task, 0, 0);
    if (!starts || !starts->count)
        return 0;

    const __u32 index = (starts->next - 1) & (ND_FILESYSTEM_STACK_CAPACITY - 1);
    const __u64 start = starts->timestamps[index];
    starts->next = index;
    starts->count--;
    if (now < start)
        return 0;

    __u32 slot = filesystem_slot;
    struct nd_filesystem_snapshot *histogram = bpf_map_lookup_elem(&fs_histograms, &slot);
    if (histogram) {
        const __u64 elapsed = now - start;
        const __u32 bucket = nd_latency_bucket(elapsed);
        __sync_fetch_and_add(&histogram->sum_nanoseconds, elapsed);
        __sync_fetch_and_add(&histogram->buckets[bucket], 1);
    }
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
