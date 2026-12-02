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
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_PID_MAP_MAX_ROWS);
    __type(key, __u32);
    __type(value, __u64[ND_FD_PID_COUNTERS]);
} fd_pid_counts SEC(".maps");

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

// The host-only programs reference only tbl_fd_global.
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
    emit_pid_event(&fd_events, FD_EVENT_OPEN, failed);
    return 0;
}

SEC("kretprobe")
int netdata_close_buffer(struct pt_regs *ctx)
{
    int failed = count_return(ctx, FD_CLOSE, FD_CLOSE_ERRORS);
    emit_pid_event(&fd_events, FD_EVENT_CLOSE, failed);
    return 0;
}

static __always_inline void count_pid_return(int failed, __u32 success_key, __u32 error_key)
{
    __u64 empty[ND_FD_PID_COUNTERS];
    __u64 *counts = pid_counters(&fd_pid_counts, empty, sizeof(empty));
    if (!counts)
        return;

    // Use fixed offsets for each outcome on kernels with limited map-value range tracking.
    if (failed)
        __sync_fetch_and_add(&counts[error_key], 1);
    else
        __sync_fetch_and_add(&counts[success_key], 1);
}

SEC("kretprobe")
int fd_map_open(struct pt_regs *ctx)
{
    int failed = count_return(ctx, FD_OPEN, FD_OPEN_ERRORS);
    count_pid_return(failed, ND_FD_PID_OPEN_OK, ND_FD_PID_OPEN_ERR);
    return 0;
}

SEC("kretprobe")
int fd_map_close(struct pt_regs *ctx)
{
    int failed = count_return(ctx, FD_CLOSE, FD_CLOSE_ERRORS);
    count_pid_return(failed, ND_FD_PID_CLOSE_OK, ND_FD_PID_CLOSE_ERR);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
