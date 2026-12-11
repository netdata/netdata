// SPDX-License-Identifier: GPL-3.0-or-later

#include <assert.h>
#include <stdint.h>
typedef uint64_t __u64;
typedef uint32_t __u32;
#ifndef __always_inline
#define __always_inline inline
#endif
#include "../pair.h"

int main(void)
{
    struct nd_accept_stack s = {};
#define enter(sk, ns, n) assert(nd_accept_pair(&s, sk, ns, 1, 0, n, 1) == 0)
#define leave(sk, ns, n, result) assert(nd_accept_pair(&s, sk, ns, 1, 1, n, 1) == result)

    // Distinct sockets in one namespace, including an intervening namespace.
    enter(1, 1, 10);
    enter(2, 2, 20);
    enter(3, 1, 10);
    leave(3, 1, 11, 1);
    leave(2, 2, 21, 1);
    leave(1, 1, 11, 0);

    // A mapped listener can nest the same socket. A separate outer event
    // must survive even after two nested calls shared the same increment.
    enter(1, 1, 11);
    enter(2, 1, 11);
    enter(2, 1, 11);
    leave(2, 1, 12, 1);
    leave(2, 1, 12, 0);
    leave(1, 1, 13, 1);

    enter(1, 1, 13);
    enter(2, 1, 13);
    assert(nd_accept_pair(&s, 2, 1, 1, 1, 0, 0) < 0);
    leave(1, 1, 14, -1);
    enter(1, 1, 14);
    leave(2, 1, 15, -1);
    enter(1, 1, 15);
    leave(1, 1, 17, -1);
    for (unsigned i = 0; i < ND_ACCEPT_DEPTH; ++i)
        enter(1, 1, 17);
    assert(nd_accept_pair(&s, 1, 1, 1, 0, 17, 1) < 0);
    for (unsigned i = 0; i <= ND_ACCEPT_DEPTH; ++i)
        leave(1, 1, 18, -1);
    enter(1, 1, 18);
    leave(1, 1, 19, 1);
    assert(s.depth == 0);
}
