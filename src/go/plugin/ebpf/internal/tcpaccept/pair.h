// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_ACCEPT_PAIR_H
#define NETDATA_EBPF_ACCEPT_PAIR_H

#define ND_ACCEPT_DEPTH 4

struct nd_accept_frame {
    __u64 listener, net, before, nested;
    __u32 path;
};

struct nd_accept_stack {
    struct nd_accept_frame frames[ND_ACCEPT_DEPTH];
    __u32 depth;
};

// An incomplete child makes the enclosing differences ambiguous. Discard
// the stack so the next well-paired call can be measured independently.
static __always_inline int nd_accept_pair(struct nd_accept_stack *stack, __u64 listener, __u64 net,
                                         __u32 path, int returning, __u64 counter, int valid)
{
    __u32 depth = stack->depth;
    if (!valid)
        goto invalid;
    if (!returning) {
        if (depth >= ND_ACCEPT_DEPTH)
            goto invalid;
        stack->frames[depth] = (struct nd_accept_frame){
            .listener = listener, .net = net, .path = path, .before = counter,
        };
        stack->depth = depth + 1;
        return 0;
    }

    if (depth == 0 || depth > ND_ACCEPT_DEPTH)
        goto invalid;
    depth--;
    stack->depth = depth;
    const struct nd_accept_frame *frame = &stack->frames[depth];
    if (frame->listener != listener || frame->net != net || frame->path != path)
        goto invalid;

    __u64 delta = counter - frame->before - frame->nested;
    if (!delta)
        return 0;
    if (delta != 1)
        goto invalid;

    // The CPU-local counter belongs to a namespace, not a socket. Debit
    // this event once from every enclosing measurement of the same counter.
#pragma clang loop unroll(full)
    for (int i = 0; i < ND_ACCEPT_DEPTH - 1; i++) {
        if (i < depth && stack->frames[i].net == net)
            stack->frames[i].nested++;
    }
    return 1;

invalid:
    stack->depth = 0;
    return -1;
}

#endif
