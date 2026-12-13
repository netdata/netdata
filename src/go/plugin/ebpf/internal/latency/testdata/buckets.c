// SPDX-License-Identifier: GPL-3.0-or-later

#include "../buckets.h"

#include <limits.h>
#include <stdio.h>

static int check(unsigned long long ns, unsigned int want)
{
    unsigned int got = nd_latency_bucket(ns);
    if (got == want)
        return 0;
    fprintf(stderr, "%llu ns landed in bucket %u, expected %u\n", ns, got, want);
    return 1;
}

int main(void)
{
    if (check(0, 0) || check(ULLONG_MAX, 23))
        return 1;
    unsigned long long limit = 2000;
    for (unsigned int i = 0; i < 23; i++, limit *= 2) {
        if (check(limit - 1, i) || check(limit, i) || check(limit + 1, i + 1))
            return 1;
    }
    return 0;
}
