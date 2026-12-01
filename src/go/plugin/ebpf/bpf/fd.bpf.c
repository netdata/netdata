// SPDX-License-Identifier: GPL-3.0-or-later
// Adapted from netdata/ebpf-co-re v1.8.0.3 src/fd_buffer.bpf.c.

#include "probe.h"

// tbl_fd_global keys in reader_libbpf.h and PID actions in reader.go.
enum fd_counter {
    FD_OPEN,
    FD_OPEN_ERRORS,
    FD_CLOSE,
    FD_CLOSE_ERRORS,
    FD_COUNTERS,
};

enum fd_action {
    FD_EVENT_OPEN,
    FD_EVENT_CLOSE,
};

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} fd_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, FD_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} tbl_fd_global SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, CONTROLLER_ENTRIES);
    __type(key, __u32);
    __type(value, __u64);
} fd_ctrl SEC(".maps");

static __always_inline int count_return(const struct pt_regs *ctx, __u32 calls, __u32 errors)
{
    // Open returns a file descriptor or -errno, and close returns zero or -errno.
    // Both fit in a signed int, including on kernels declaring the helper as long.
    int failed = (__s32)probe_return_value(ctx) < 0;
    count_event(&tbl_fd_global, calls);
    if (failed)
        count_event(&tbl_fd_global, errors);
    return failed;
}

// Only the PID programs reference the controller and ring.
SEC("kretprobe")
int fd_host_open(struct pt_regs *ctx)
{
    count_return(ctx, FD_OPEN, FD_OPEN_ERRORS);
    return 0;
}

SEC("kretprobe")
int fd_host_close(struct pt_regs *ctx)
{
    count_return(ctx, FD_CLOSE, FD_CLOSE_ERRORS);
    return 0;
}

SEC("kretprobe")
int netdata_sys_open_buffer(struct pt_regs *ctx)
{
    int failed = count_return(ctx, FD_OPEN, FD_OPEN_ERRORS);
    emit_pid_event(&fd_ctrl, &fd_events, FD_EVENT_OPEN, failed);
    return 0;
}

SEC("kretprobe")
int netdata_close_buffer(struct pt_regs *ctx)
{
    int failed = count_return(ctx, FD_CLOSE, FD_CLOSE_ERRORS);
    emit_pid_event(&fd_ctrl, &fd_events, FD_EVENT_CLOSE, failed);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
