// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROBE_H
#define NETDATA_GO_EBPF_PROBE_H

// Libbpf's BPF helpers use these kernel scalar types. Keep this translation
// unit independent of build-host Linux and vmlinux headers.
typedef unsigned short __u16;
typedef unsigned int __u32;
typedef unsigned long long __u64;
typedef int __s32;
typedef long long __s64;
typedef __u16 __be16;
typedef __u32 __be32;
typedef __u32 __wsum;

#include <bpf/bpf_helpers.h>
#include "../internal/pidring/wire.h"

#if defined(__TARGET_ARCH_x86) == defined(__TARGET_ARCH_arm64)
#error "select exactly one BPF target: __TARGET_ARCH_x86 or __TARGET_ARCH_arm64"
#endif

struct pt_regs;

#if defined(__TARGET_ARCH_x86)
struct pt_regs {
    unsigned long ax;
} __attribute__((preserve_access_index));

static __always_inline __u64 probe_return_value(const struct pt_regs *ctx)
{
    return ctx->ax;
}
#else
// The arm64 kprobe context starts with its user register frame.
struct user_pt_regs {
    __u64 regs[31];
} __attribute__((preserve_access_index));

static __always_inline __u64 probe_return_value(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[0];
}
#endif

// Map types from the Linux BPF UAPI.
enum {
    BPF_MAP_TYPE_ARRAY = 2,
    BPF_MAP_TYPE_PERCPU_ARRAY = 6,
    BPF_MAP_TYPE_RINGBUF = 27,
};

enum {
    APPS_ENABLED = 0,
    CONTROLLER_ENTRIES = 6,
    RING_SIZE = 1 << 20,
};

static __always_inline void count_event(void *global, __u32 key)
{
    __u64 *count = bpf_map_lookup_elem(global, &key);
    if (count)
        __sync_fetch_and_add(count, 1);
}

static __always_inline void emit_pid_event(void *ctrl, void *events, unsigned char action, unsigned char error)
{
    __u32 key = APPS_ENABLED;
    const __u64 *enabled = bpf_map_lookup_elem(ctrl, &key);
    if (!enabled || !*enabled)
        return;

    struct nd_wire_event *event = bpf_ringbuf_reserve(events, sizeof(*event), 0);
    if (!event)
        return;

    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __builtin_memset(event, 0, sizeof(*event));
    event->time = bpf_ktime_get_ns();
    event->tid = (__u32)pid_tgid;
    event->tgid = (__u32)(pid_tgid >> 32);
    event->action = action;
    event->error = error;
    bpf_ringbuf_submit(event, 0);
}

#endif
