// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include "../internal/irq/layout.h"

enum { BPF_MAP_TYPE_PERCPU_HASH = 5 };

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __type(key, __u32);
    __type(value, struct nd_irq_timing);
    __uint(max_entries, ND_IRQ_VECTOR_SLOTS);
} irq_vectors SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_HASH);
    __type(key, __u32);
    __type(value, struct nd_irq_timing);
    __uint(max_entries, ND_IRQ_MAX_DEVICES);
} irq_devices SEC(".maps");

static __always_inline void vector_enter(__u32 key)
{
    struct nd_irq_timing *value = bpf_map_lookup_elem(&irq_vectors, &key);
    if (value)
        value->started = bpf_ktime_get_ns();
}

static __always_inline void finish(struct nd_irq_timing *value)
{
    __u64 started = value->started;
    value->started = 0;
    if (started) {
        __u64 now = bpf_ktime_get_ns();
        // The kernel's fast monotonic clock can step back during a clock update.
        if (now >= started)
            value->total += now - started;
    }
}

static __always_inline void vector_exit(__u32 key)
{
    struct nd_irq_timing *value = bpf_map_lookup_elem(&irq_vectors, &key);
    if (value)
        finish(value);
}

SEC("raw_tracepoint/softirq_entry")
int softirq_entry(__u64 *args)
{
    __u32 vector = args[0];
    if (vector < ND_SOFTIRQ_COUNT)
        vector_enter(vector);
    return 0;
}

SEC("raw_tracepoint/softirq_exit")
int softirq_exit(__u64 *args)
{
    __u32 vector = args[0];
    if (vector < ND_SOFTIRQ_COUNT)
        vector_exit(vector);
    return 0;
}

// The raw tracepoint recursion guard can suppress one callback of an arm64
// pseudo-NMI that interrupts these probes. Check both programs' recursion_misses
// when validating on pseudo-NMI hardware: a missed exit and later missed entry
// on the same IRQ can leave a stale start for a subsequent exit.
SEC("raw_tracepoint/irq_handler_entry")
int irq_handler_entry(__u64 *args)
{
    __u32 irq = args[0];
    struct nd_irq_timing *value = bpf_map_lookup_elem(&irq_devices, &irq);
    if (!value) {
        struct nd_irq_timing empty = {};
        bpf_map_update_elem(&irq_devices, &irq, &empty, BPF_NOEXIST);
        // The same IRQ can establish its map key concurrently on another CPU.
        value = bpf_map_lookup_elem(&irq_devices, &irq);
        if (!value) {
            __u32 dropped = ND_HARDIRQ_DEVICE_DROPS;
            struct nd_irq_timing *losses = bpf_map_lookup_elem(&irq_vectors, &dropped);
            if (losses)
                __sync_fetch_and_add(&losses->total, 1);
            return 0;
        }
    }

    // Linux executes each primary action of this IRQ sequentially on a CPU.
    value->started = bpf_ktime_get_ns();
    return 0;
}

SEC("raw_tracepoint/irq_handler_exit")
int irq_handler_exit(__u64 *args)
{
    __u32 irq = args[0];
    struct nd_irq_timing *value = bpf_map_lookup_elem(&irq_devices, &irq);
    if (value)
        finish(value);
    return 0;
}

#if defined(__TARGET_ARCH_x86)
#define ND_DEFINE_VECTOR(tracepoint, dimension) \
    SEC("raw_tracepoint/" #tracepoint "_entry") \
    int tracepoint##_entry(__u64 *args) \
    { \
        vector_enter(ND_HARDIRQ_##dimension); \
        return 0; \
    } \
    SEC("raw_tracepoint/" #tracepoint "_exit") \
    int tracepoint##_exit(__u64 *args) \
    { \
        vector_exit(ND_HARDIRQ_##dimension); \
        return 0; \
    }

ND_HARDIRQ_VECTORS(ND_DEFINE_VECTOR)
#undef ND_DEFINE_VECTOR
#endif

char LICENSE[] SEC("license") = "GPL";
