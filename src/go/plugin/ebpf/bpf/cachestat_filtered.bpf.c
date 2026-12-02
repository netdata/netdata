// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"

struct address_space;

struct page {
    struct address_space *mapping;
};

static __always_inline int should_count_dirtied_page(const struct pt_regs *ctx)
{
    const __u64 *regs = (const __u64 *)ctx;
    // The first argument to __set_page_dirty is in RDI (byte 112) or X0.
#if defined(__TARGET_ARCH_x86)
    const struct page *page = (const struct page *)regs[112 / sizeof(*regs)];
#else
    const struct page *page = (const struct page *)regs[0];
#endif

    // Resolve the live mapping offset through BTF. Helper 4 also works on older
    // kernels with this hook that predate bpf_probe_read_kernel.
    struct address_space *mapping;
    if (bpf_probe_read(&mapping, sizeof(mapping), __builtin_preserve_access_index(&page->mapping)))
        return 0;
    return mapping != 0;
}

#include "cachestat.h"
