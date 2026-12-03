// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"

// Direct dirty hooks can count every entry without kernel BTF.
static __always_inline int should_count_dirtied_page(const struct pt_regs *ctx)
{
    return 1;
}

#include "cachestat.h"
