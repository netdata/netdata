// SPDX-License-Identifier: GPL-3.0-or-later

#include "process_identity.h"
#include "../internal/swap/counters.h"

struct page {
    unsigned long compound_head;
    unsigned long memcg_data;
} __attribute__((preserve_access_index));

struct folio {
    unsigned long memcg_data;
} __attribute__((preserve_access_index));

struct cgroup_root {
    int hierarchy_id;
} __attribute__((preserve_access_index));

struct cgroup_subsys_state {
    struct cgroup *cgroup;
} __attribute__((preserve_access_index));

struct mem_cgroup {
    struct cgroup_subsys_state css;
} __attribute__((preserve_access_index));

struct obj_cgroup {
    struct mem_cgroup *memcg;
} __attribute__((preserve_access_index));

struct uncharge_gather {
    struct mem_cgroup *memcg;
    struct obj_cgroup *objcg;
} __attribute__((preserve_access_index));

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_SWAP_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} swap_counts SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} swap_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_PROCESS_SCOPE_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} swap_scoped_counts SEC(".maps");

struct {
    __uint(type, PROCESS_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} swap_reader_filter SEC(".maps");

static __always_inline unsigned long swap_page_binding(const struct page *page)
{
    if (!bpf_core_field_exists(page->memcg_data) || !bpf_core_field_exists(page->compound_head))
        return 0;

    // page_folio(): a compound tail points at its head with the low bit set.
    unsigned long head;
    if (BPF_CORE_READ_INTO(&head, page, compound_head))
        return 0;
    if (head & 1)
        page = (const struct page *)(head - 1);
    return BPF_CORE_READ(page, memcg_data);
}

static __always_inline unsigned long swap_folio_binding(const struct folio *folio)
{
    if (!bpf_core_field_exists(folio->memcg_data))
        return 0;
    return BPF_CORE_READ(folio, memcg_data);
}

static __always_inline __u64 swap_charge_owner(unsigned long binding)
{
    // LRU folio charges set neither the slab extension flag nor the kmem flag.
    if (!binding || (binding & 3))
        return 0;

    // The LRU charge conversion (f1cf8d2f36dc) changed uncharge_gather's
    // charge pointer as well as folio->memcg_data.
    int object_charge = bpf_core_field_exists(((struct uncharge_gather *)0)->objcg);
    int direct_charge = bpf_core_field_exists(((struct uncharge_gather *)0)->memcg);
    if (object_charge == direct_charge)
        return 0;

    struct mem_cgroup *memcg = (struct mem_cgroup *)binding;
    if (object_charge) {
        if (!bpf_core_field_exists(((struct obj_cgroup *)0)->memcg))
            return 0;
        memcg = BPF_CORE_READ((struct obj_cgroup *)binding, memcg);
    }
    if (!memcg || !bpf_core_field_exists(memcg->css.cgroup) ||
        !bpf_core_field_exists(((struct cgroup *)0)->root) ||
        !bpf_core_field_exists(((struct cgroup_root *)0)->hierarchy_id) ||
        !bpf_core_field_exists(((struct cgroup *)0)->kn) ||
        !bpf_core_field_exists(((struct kernfs_node *)0)->id))
        return 0;

    // The unified hierarchy acquires ID 0 at boot. Kernfs IDs from
    // legacy hierarchies are allocated separately and can collide.
    struct cgroup *cgroup = BPF_CORE_READ(memcg, css.cgroup);
    int hierarchy;
    if (!cgroup || BPF_CORE_READ_INTO(&hierarchy, cgroup, root, hierarchy_id) || hierarchy != 0)
        return 0;
    return BPF_CORE_READ(cgroup, kn, id);
}

static __always_inline void swap_emit(__u32 kind, unsigned long binding)
{
    struct nd_process_event event = {
        .time_ns = bpf_ktime_get_ns(),
        .kind = kind,
        .cgroup_id = swap_charge_owner(binding),
    };
    if (process_stable_image(bpf_get_current_task_btf(), &event)) {
        event.tgid = 0;
        event.group_birth_ns = 0;
        event.image_id = 0;
    }
    if (bpf_ringbuf_output(&swap_events, &event, sizeof(event), 0))
        count_event(&swap_scoped_counts, ND_PROCESS_SCOPE_LOSS);
}

// The loader selects one attachment per direction and one fixed context slot
// for the page or folio. Host probes do not access the argument or scope maps.
#define SWAP_PROBES(name, counter, kind)                                                    \
    SEC("fentry")                                                                          \
    int swap_##name(__u64 *ctx)                                                             \
    {                                                                                      \
        count_event(&swap_counts, counter);                                                \
        return 0;                                                                          \
    }                                                                                      \
                                                                                           \
    SEC("fentry")                                                                          \
    int swap_##name##_page(__u64 *ctx)                                                      \
    {                                                                                      \
        count_event(&swap_counts, counter);                                                \
        swap_emit(kind, swap_page_binding((const struct page *)ctx[0]));                   \
        return 0;                                                                          \
    }                                                                                      \
                                                                                           \
    SEC("fentry")                                                                          \
    int swap_##name##_folio_first(__u64 *ctx)                                               \
    {                                                                                      \
        count_event(&swap_counts, counter);                                                \
        swap_emit(kind, swap_folio_binding((const struct folio *)ctx[0]));                 \
        return 0;                                                                          \
    }                                                                                      \
                                                                                           \
    SEC("fentry")                                                                          \
    int swap_##name##_folio_second(__u64 *ctx)                                              \
    {                                                                                      \
        count_event(&swap_counts, counter);                                                \
        swap_emit(kind, swap_folio_binding((const struct folio *)ctx[1]));                 \
        return 0;                                                                          \
    }

SWAP_PROBES(read, ND_SWAP_READ, ND_PROCESS_EVENT_SWAP_READ)
SWAP_PROBES(write, ND_SWAP_WRITE, ND_PROCESS_EVENT_SWAP_WRITE)

SEC("fentry/proc_tgid_stat")
int BPF_PROG(swap_proc_witness, void *seq, const struct pid_namespace *proc_ns,
             const struct pid *subject_pid, const struct task_struct *subject)
{
    return process_proc_observation(proc_ns, subject_pid, subject, &swap_reader_filter,
                                    &swap_events, &swap_scoped_counts);
}

char LICENSE[] SEC("license") = "GPL";
