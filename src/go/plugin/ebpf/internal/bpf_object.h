// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_BPF_OBJECT_H
#define NETDATA_GO_EBPF_BPF_OBJECT_H

#include <bpf/libbpf.h>

static inline struct bpf_object *nd_bpf_object_open(const void *elf, size_t size, const char *name,
                                                    const char *btf_path)
{
    const struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .object_name = name,
        .btf_custom_path = btf_path,
        .bpf_token_path = "",
    };
    return bpf_object__open_mem(elf, size, &options);
}

#endif
