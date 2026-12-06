// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_IMAGE_LIFETIME_H
#define NETDATA_GO_EBPF_VFS_IMAGE_LIFETIME_H

struct signal_struct;

struct task_struct___vfs_lifetime {
    struct signal_struct *signal;
} __attribute__((preserve_access_index));

// The collector uses the signal address only inside BPF programs. Its map
// descriptor is write-only. A privileged map inspector can reopen it by ID.
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_VFS_MAX_APPS);
    __uint(map_flags, 1U << 4); // BPF_F_WRONLY
    __type(key, __u64);
    __type(value, struct nd_vfs_image);
} vfs_signal_images SEC(".maps");

static __always_inline __u64 vfs_image_signal(const struct task_struct *task)
{
    const struct task_struct___vfs_lifetime *subject = (const void *)task;
    return (__u64)BPF_CORE_READ(subject, signal);
}

static __always_inline void vfs_end_image(const struct nd_vfs_image *image)
{
    struct nd_vfs_totals *totals = bpf_map_lookup_elem(&vfs_app_counts, image);
    if (totals)
        __sync_val_compare_and_swap(&totals->terminal_ns, 0, bpf_ktime_get_ns());
}

static __always_inline int vfs_same_group(const struct nd_vfs_image *first, const struct nd_vfs_image *second)
{
    return first->tgid == second->tgid && first->group_birth_ns == second->group_birth_ns;
}

static __always_inline int vfs_index_image(const struct task_struct *task, const struct nd_vfs_image *image)
{
    __u64 signal = vfs_image_signal(task);
    if (signal) {
        const struct nd_vfs_image *previous = bpf_map_lookup_elem(&vfs_signal_images, &signal);
        if (previous) {
            if (vfs_same_group(previous, image) && previous->image_id == image->image_id)
                return 1;

            // A stable new image or reuse of the signal allocation proves that
            // the older image has ended, even if its lifecycle hook was missed.
            struct nd_vfs_image ended = *previous;
            vfs_end_image(&ended);
        }
        if (!bpf_map_update_elem(&vfs_signal_images, &signal, image, BPF_ANY))
            return 1;
    }
    count_event(&vfs_scope_loss, ND_VFS_IMAGE_LIFETIME_FAILURE);
    return 0;
}

static __always_inline struct nd_vfs_totals *vfs_image_entry(const struct task_struct *task,
                                                            const struct nd_vfs_image *image)
{
    struct nd_vfs_totals *totals = bpf_map_lookup_elem(&vfs_app_counts, image);
    if (totals)
        return totals;

    // Index the image before admitting counts. If the count map is full,
    // the next operation can retry, and the signal or exec hook owns cleanup.
    if (!vfs_index_image(task, image))
        return 0;
    struct nd_vfs_totals empty = {};
    bpf_map_update_elem(&vfs_app_counts, image, &empty, BPF_NOEXIST);
    totals = bpf_map_lookup_elem(&vfs_app_counts, image);
    if (!totals)
        count_event(&vfs_scope_loss, ND_VFS_APP_INSERT_FAILURE);
    return totals;
}

static __always_inline void vfs_end_signal_image(__u64 signal)
{
    if (!signal)
        return;
    const struct nd_vfs_image *indexed = bpf_map_lookup_elem(&vfs_signal_images, &signal);
    if (!indexed)
        return;

    struct nd_vfs_image image = *indexed;
    vfs_end_image(&image);
    bpf_map_delete_elem(&vfs_signal_images, &signal);
}

// free_signal_struct calls this after the final signal reference drops. Each
// task releases that reference only after it has ceased running and been reaped.
SEC("fentry")
int BPF_PROG(vfs_image_signal_free, const struct signal_struct *signal)
{
    vfs_end_signal_image((__u64)signal);
    return 0;
}

// The fallback runs before the slab can reuse the address. Only the exact
// address of a tracked signal can retire a row.
SEC("fentry")
int BPF_PROG(vfs_image_slab_free, const void *cache, const void *object)
{
    vfs_end_signal_image((__u64)object);
    return 0;
}

SEC("fexit/begin_new_exec")
int vfs_image_exec(void *ctx)
{
    const struct task_struct *task = bpf_get_current_task_btf();
    __u64 signal = vfs_image_signal(task);
    if (!signal)
        return 0;
    const struct nd_vfs_image *indexed = bpf_map_lookup_elem(&vfs_signal_images, &signal);
    if (!indexed)
        return 0;

    // The generation advances after de_thread, before some fatal exec errors.
    // Inspect the identity even while in_execve is still set.
    struct nd_vfs_image previous = *indexed;
    struct nd_process_event event = {};
    if (process_identity(task, &event))
        return 0;
    if (previous.tgid == event.tgid && previous.group_birth_ns == event.group_birth_ns &&
        previous.image_id != event.image_id) {
        vfs_end_image(&previous);
        bpf_map_delete_elem(&vfs_signal_images, &signal);
    }
    return 0;
}

#endif
