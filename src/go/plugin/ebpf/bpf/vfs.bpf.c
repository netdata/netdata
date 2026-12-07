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
    __uint(max_entries, ND_VFS_SCOPE_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} vfs_scope_loss SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_VFS_MAX_CGROUPS);
    __type(key, __u64);
    __type(value, struct nd_vfs_totals);
} vfs_cg_counts SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_VFS_MAX_APPS);
    __type(key, struct nd_vfs_image);
    __type(value, struct nd_vfs_totals);
} vfs_app_counts SEC(".maps");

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

static __always_inline void vfs_count(struct nd_vfs_counts *counts, __u32 operation, __s64 result)
{
    __sync_fetch_and_add(&counts->calls, 1);
    if (result < 0)
        __sync_fetch_and_add(&counts->errors, 1);
    else if ((operation == ND_VFS_READ || operation == ND_VFS_WRITE) && result > 0)
        __sync_fetch_and_add(&counts->bytes, (__u64)result);
}

static __always_inline void vfs_complete(__u32 operation, __s64 result)
{
    struct nd_vfs_counts *counts = bpf_map_lookup_elem(&vfs_counts, &operation);
    if (counts)
        vfs_count(counts, operation, result);
}

static __always_inline struct nd_vfs_totals *vfs_scope_entry(void *map, const void *key, __u32 failure)
{
    struct nd_vfs_totals *totals = bpf_map_lookup_elem(map, key);
    if (!totals) {
        struct nd_vfs_totals empty = {};
        bpf_map_update_elem(map, key, &empty, BPF_NOEXIST);
        // A racing insert for the same key is usable even if our update failed.
        totals = bpf_map_lookup_elem(map, key);
        if (!totals)
            count_event(&vfs_scope_loss, failure);
    }
    return totals;
}

static __always_inline void vfs_ordered_add(__u64 *counter)
{
    // Keep the result live so the compiler emits the ordered fetch form.
    __u64 prior = __sync_fetch_and_add(counter, 1);
    asm volatile("" : "+r"(prior) : : "memory");
}

static __always_inline void vfs_record_last(__u64 *last)
{
    __u64 now = bpf_ktime_get_ns();
    __u64 previous = *(volatile __u64 *)last;
#pragma unroll
    for (int attempt = 0; attempt < 4; attempt++) {
        if (previous >= now)
            return;
        __u64 seen = __sync_val_compare_and_swap(last, previous, now);
        if (seen == previous)
            return;
        previous = seen;
    }
    if (previous < now) {
        // Keep counts valid, but withhold this image's terminal time after
        // contention defeats the bounded attempts to advance its watermark.
        __u64 prior = __sync_lock_test_and_set(last, ~0ULL);
        asm volatile("" : "+r"(prior) : : "memory");
    }
}

static __always_inline void vfs_count_scope(struct nd_vfs_totals *totals, __u32 operation, __s64 result, int app)
{
    if (!totals)
        return;
    // A snapshot is coherent when completed before its reads agrees with
    // started after them. Writers may overlap without serializing each other.
    vfs_ordered_add(&totals->started);
    vfs_count(&totals->operations[operation], operation, result);
    if (app)
        vfs_record_last(&totals->last_ns);
    vfs_ordered_add(&totals->completed);
}

static __always_inline struct nd_vfs_image vfs_image(const struct nd_process_event *event)
{
    return (struct nd_vfs_image){
        .group_birth_ns = event->group_birth_ns,
        .image_id = event->image_id,
        .tgid = event->tgid,
    };
}

#include "vfs_image_lifetime.h"
#include "vfs_cgroup_lifetime.h"

static __always_inline void vfs_scoped_complete(__u32 operation, __s64 result)
{
    if (bpf_core_field_exists(((struct task_struct *)0)->cgroups)) {
        __u64 cgroup = bpf_get_current_cgroup_id();
        if (cgroup)
            vfs_count_scope(vfs_scope_entry(&vfs_cg_counts, &cgroup, ND_VFS_CGROUP_INSERT_FAILURE),
                            operation, result, 0);
    }

    struct nd_process_event event = {};
    const struct task_struct *task = bpf_get_current_task_btf();
    if (process_stable_image(task, &event) || !event.tgid) {
        count_event(&vfs_scope_loss, ND_VFS_UNSTABLE_APP);
        return;
    }
    struct nd_vfs_image image = vfs_image(&event);
    vfs_count_scope(vfs_image_entry(task, &image), operation, result, 1);
}

// The loader checks the BTF layout before selecting a fixed return slot.
// Read the full context slot and then sign-extend int returns from the low bits.
#define VFS_PROBES(name, operation, kind, bits, slot)                     \
    SEC("fexit")                                                        \
    int name##_##slot(const volatile __u64 *ctx)                         \
    {                                                                   \
        vfs_complete(operation, (__s##bits)ctx[slot]);                   \
        return 0;                                                       \
    }                                                                   \
                                                                        \
    SEC("fexit")                                                        \
    int name##_##slot##_scoped(const volatile __u64 *ctx)                \
    {                                                                   \
        __s64 result = (__s##bits)ctx[slot];                              \
        vfs_complete(operation, result);                                \
        vfs_scoped_complete(operation, result);                          \
        return 0;                                                       \
    }

#define VFS_VARIABLE_PROBES(name, operation, kind, bits, first, second) \
    VFS_PROBES(name, operation, kind, bits, first)                     \
    VFS_PROBES(name, operation, kind, bits, second)

ND_VFS_TARGETS(VFS_PROBES, VFS_VARIABLE_PROBES, VFS_PROBES)

static __always_inline void vfs_witness_counts(struct nd_vfs_witness *record)
{
    struct nd_vfs_image image = vfs_image(&record->event);
    record->event.time_ns = bpf_ktime_get_ns();
    struct nd_vfs_totals *totals = bpf_map_lookup_elem(&vfs_app_counts, &image);
    if (!totals) {
        // The key was absent after the witness timestamp, so its counts
        // were zero at that boundary for this live image. The final signal
        // release or a change of generation precedes reclamation.
        record->counts_valid = 1;
        return;
    }

    __u64 completed = __sync_fetch_and_add(&totals->completed, 0);
    record->event.time_ns = bpf_ktime_get_ns();
#pragma unroll
    for (int i = 0; i < ND_VFS_OPERATIONS; i++) {
        const volatile struct nd_vfs_counts *counts = &totals->operations[i];
        record->operations[i].calls = counts->calls;
        record->operations[i].errors = counts->errors;
        record->operations[i].bytes = counts->bytes;
    }
    record->counts_valid = completed == __sync_fetch_and_add(&totals->started, 0);
}

SEC("fentry/proc_tgid_stat")
int BPF_PROG(vfs_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    const __u32 key = 0;
    const __u64 *filter = bpf_map_lookup_elem(&vfs_reader_filter, &key);
    __u64 expected = filter ? *(const volatile __u64 *)filter : 0;
    if (!expected)
        return 0;

    const struct task_struct *reader = bpf_get_current_task_btf();
    const struct pid *reader_pid = BPF_CORE_READ(reader, thread_pid);
    if (!reader_pid)
        return 0;
    const struct upid *reader_upid = pid_at_level(reader_pid, BPF_CORE_READ(reader_pid, level));
    if (!reader_upid)
        return 0;
    __u32 reader_tid = BPF_CORE_READ(reader_upid, nr);
    if (reader_tid != (__u32)expected)
        return 0;
    __u32 reader_pidns = BPF_CORE_READ(reader_upid, ns, ns.inum);
    if (reader_pidns != expected >> 32)
        return 0;

    struct nd_vfs_witness record = {
        .event = {
            .time_ns = bpf_ktime_get_ns(),
            .kind = ND_PROCESS_EVENT_PROC_WITNESS,
            .reader_pidns = reader_pidns,
            .reader_tid = reader_tid,
        },
    };
    const struct upid *subject_upid = pid_at_level(subject_pid, BPF_CORE_READ(proc_ns, level));
    if (!subject_upid || BPF_CORE_READ_INTO(&record.event.subject_pid, subject_upid, nr) ||
        !record.event.subject_pid) {
        count_event(&vfs_scope_loss, ND_VFS_WITNESS_LOSS);
        return 0;
    }

    int identity = process_stable_image(subject, &record.event);
    if (!identity && record.event.tgid) {
        vfs_witness_counts(&record);
        struct nd_process_event after = {};
        identity = process_stable_image(subject, &after);
        if (!identity && (after.tgid != record.event.tgid || after.group_birth_ns != record.event.group_birth_ns ||
                          after.image_id != record.event.image_id))
            identity = 1;
    }
    if (identity) {
        record.event.tgid = 0;
        record.event.group_birth_ns = 0;
        record.event.image_id = 0;
        record.counts_valid = 0;
        if (identity < 0)
            count_event(&vfs_scope_loss, ND_VFS_WITNESS_LOSS);
    }
    if (bpf_ringbuf_output(&vfs_events, &record, sizeof(record), 0))
        count_event(&vfs_scope_loss, ND_VFS_WITNESS_LOSS);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
