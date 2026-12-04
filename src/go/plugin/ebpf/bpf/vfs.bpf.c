// SPDX-License-Identifier: GPL-3.0-or-later

#include "process_identity.h"
#include "../internal/vfs/counters.h"
#include "../internal/vfs/targets.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_VFS_OPERATIONS);
    __type(key, __u32);
    __type(value, struct nd_vfs_counts);
} vfs_counts SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} vfs_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_SCOPE_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} vfs_scoped_counts SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} vfs_reader_filter SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct nd_vfs_sync_check);
} vfs_sync_check SEC(".maps");

struct super_block {
    __u32 s_dev;
} __attribute__((preserve_access_index));

struct inode {
    unsigned long i_ino;
    struct super_block *i_sb;
} __attribute__((preserve_access_index));

struct file {
    struct inode *f_inode;
} __attribute__((preserve_access_index));

// Attached only while exercising sync calls on the private startup file.
SEC("fexit")
int vfs_check_sync(const volatile __u64 *ctx)
{
    if ((__s32)ctx[4] != 0)
        return 0;

    const __u32 key = 0;
    struct nd_vfs_sync_check *check = bpf_map_lookup_elem(&vfs_sync_check, &key);
    if (!check)
        return 0;

    const struct file *file = (const struct file *)ctx[0];
    const struct inode *inode = BPF_CORE_READ(file, f_inode);
    unsigned long ino;
    __u32 dev;
    if (inode && !BPF_CORE_READ_INTO(&ino, inode, i_ino) && ino == check->inode &&
        !BPF_CORE_READ_INTO(&dev, inode, i_sb, s_dev) && dev == check->device)
        __sync_fetch_and_add(&check->hits, 1);
    return 0;
}

static __always_inline void vfs_emit(__u32 kind, __s64 result)
{
    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = kind,
        .detail = (__u64)result,
    };
    if (bpf_core_field_exists(((struct task_struct *)0)->cgroups))
        event.cgroup_id = bpf_get_current_cgroup_id();

    // An unsettled executable invalidates only the app identity.
    if (process_stable_image(bpf_get_current_task_btf(), &event)) {
        event.tgid = 0;
        event.group_birth_ns = 0;
        event.image_id = 0;
    }
    if (bpf_ringbuf_output(&vfs_events, &event, sizeof(event), 0))
        count_event(&vfs_scoped_counts, ND_PROCESS_SCOPE_LOSS);
}

static __always_inline void vfs_complete(__u32 operation, __s64 result)
{
    struct nd_vfs_counts *counts = bpf_map_lookup_elem(&vfs_counts, &operation);
    if (!counts)
        return;

    __sync_fetch_and_add(&counts->calls, 1);
    if (result < 0)
        __sync_fetch_and_add(&counts->errors, 1);
    else if ((operation == ND_VFS_READ || operation == ND_VFS_WRITE) && result > 0)
        __sync_fetch_and_add(&counts->bytes, (__u64)result);
}

// The loader checks the BTF layout before selecting a fixed return slot.
// Read the full context slot and then sign-extend int returns from the low bits.
#define VFS_PROBES(name, operation, kind, bits, slot)                     \
    SEC("fexit")                                                        \
    int name##_##slot(const volatile __u64 *ctx)                         \
    {                                                                   \
        vfs_complete(operation, (__s##bits)ctx[slot]);                  \
        return 0;                                                       \
    }                                                                   \
                                                                        \
    SEC("fexit")                                                        \
    int name##_##slot##_scoped(const volatile __u64 *ctx)                \
    {                                                                   \
        __s64 result = (__s##bits)ctx[slot];                             \
        vfs_complete(operation, result);                                \
        vfs_emit(kind, result);                                         \
        return 0;                                                       \
    }

#define VFS_VARIABLE_PROBES(name, operation, kind, bits, first, second) \
    VFS_PROBES(name, operation, kind, bits, first)                    \
    VFS_PROBES(name, operation, kind, bits, second)

ND_VFS_TARGETS(VFS_PROBES, VFS_VARIABLE_PROBES, VFS_PROBES)

SEC("fentry/proc_tgid_stat")
int BPF_PROG(vfs_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    return process_proc_observation(proc_ns, subject_pid, subject, &vfs_reader_filter,
                                    &vfs_events, &vfs_scoped_counts);
}

char LICENSE[] SEC("license") = "GPL";
