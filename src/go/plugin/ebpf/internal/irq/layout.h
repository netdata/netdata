// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_IRQ_LAYOUT_H
#define NETDATA_GO_EBPF_IRQ_LAYOUT_H

// Linux's fixed softirq order (include/linux/interrupt.h).
#define ND_SOFTIRQ_VECTORS(X) \
    X(HI) \
    X(TIMER) \
    X(NET_TX) \
    X(NET_RX) \
    X(BLOCK) \
    X(IRQ_POLL) \
    X(TASKLET) \
    X(SCHED) \
    X(HRTIMER) \
    X(RCU)

// The raw tracepoint stem and the released dimension name can differ.
#define ND_HARDIRQ_VECTORS(X) \
    X(thermal_apic, apic_thermal) \
    X(threshold_apic, apic_threshold) \
    X(error_apic, apic_error) \
    X(deferred_error_apic, apic_deferred_error) \
    X(spurious_apic, apic_spurious) \
    X(call_function, func_call) \
    X(call_function_single, func_call_single) \
    X(reschedule, reschedule) \
    X(local_timer, local_timer) \
    X(irq_work, irq_work) \
    X(x86_platform_ipi, x86_platform_ipi)

#define ND_SOFTIRQ_INDEX(vector) ND_SOFTIRQ_##vector,
enum {
    ND_SOFTIRQ_VECTORS(ND_SOFTIRQ_INDEX)
    ND_SOFTIRQ_COUNT,
};
#undef ND_SOFTIRQ_INDEX

#define ND_HARDIRQ_INDEX(tracepoint, dimension) ND_HARDIRQ_##dimension,
enum {
    ND_HARDIRQ_VECTORS(ND_HARDIRQ_INDEX)
    ND_HARDIRQ_VECTOR_COUNT,
    ND_HARDIRQ_DEVICE_DROPS = ND_HARDIRQ_VECTOR_COUNT,
    ND_IRQ_VECTOR_SLOTS,
    ND_IRQ_MAX_DEVICES = 4096,
};
#undef ND_HARDIRQ_INDEX

// Per-CPU layout shared by the BPF object and the reader.
struct nd_irq_timing {
    unsigned long long started;
    unsigned long long total;
};

_Static_assert(sizeof(struct nd_irq_timing) == 16, "per-CPU IRQ timing value size");
_Static_assert(ND_IRQ_VECTOR_SLOTS >= ND_SOFTIRQ_COUNT, "vector map must have room for softirqs");

#endif
