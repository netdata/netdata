// SPDX-License-Identifier: GPL-3.0-or-later
#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>

static long wait_until(__u32 iteration, void *deadline)
{
    return bpf_ktime_get_ns() >= *(__u64 *)deadline;
}

// Stretch the gap between the cloned bio and its original request in the test guest.
SEC("kretprobe/end_clone_bio")
int delay_clone_return(void *ctx)
{
    __u64 deadline = bpf_ktime_get_ns() + 1000000;
    bpf_loop(32768, wait_until, &deadline, 0);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
