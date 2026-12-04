// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SWAP_TARGETS_H
#define NETDATA_GO_EBPF_SWAP_TARGETS_H

#include <bpf/btf.h>
#include <errno.h>
#include <stdbool.h>
#include <string.h>

enum nd_swap_probe {
    ND_SWAP_PROBE_HOST,
    ND_SWAP_PROBE_PAGE,
    ND_SWAP_PROBE_FOLIO_FIRST,
    ND_SWAP_PROBE_FOLIO_SECOND,
    ND_SWAP_PROBES,
};

struct nd_swap_target {
    const char *name;
    enum nd_swap_probe probe;
};

static inline const char *nd_swap_parameter_struct(const struct btf *btf, const struct btf_param *parameter)
{
    int id = btf__resolve_type(btf, parameter->type);
    if (id < 0)
        return NULL;
    const struct btf_type *type = btf__type_by_id(btf, id);
    if (!type || !btf_is_ptr(type))
        return NULL;

    id = btf__resolve_type(btf, type->type);
    if (id < 0)
        return NULL;
    type = btf__type_by_id(btf, id);
    return type && btf_is_struct(type) ? btf__name_by_offset(btf, type->name_off) : NULL;
}

static inline int nd_swap_target_resolve(const struct btf *btf, const char *outer, const char *older,
                                         bool write, struct nd_swap_target *target)
{
    // Attach just one outer handler. A present but unknown ABI fails here
    // instead of falling back to an older symbol that may be called inside it.
    target->name = outer;
    int id = btf__find_by_name_kind(btf, outer, BTF_KIND_FUNC);
    if (id == -ENOENT) {
        target->name = older;
        id = btf__find_by_name_kind(btf, older, BTF_KIND_FUNC);
    }
    if (id < 0)
        return id;

    const struct btf_type *function = btf__type_by_id(btf, id);
    const struct btf_type *proto = btf__type_by_id(btf, function->type);
    if (!proto || !btf_is_func_proto(proto))
        return -ENOTSUP;

    // Older reads returned int; newer reads return void.
    if (write || proto->type) {
        int result = btf__resolve_type(btf, proto->type);
        const struct btf_type *return_type = result > 0 ? btf__type_by_id(btf, result) : NULL;
        if (!return_type || !btf_is_int(return_type) || return_type->size != sizeof(int))
            return -ENOTSUP;
    }

    const struct btf_param *parameters = btf_params(proto);
    unsigned int nr_params = btf_vlen(proto);
    if (nr_params < 1)
        return -ENOTSUP;

    const char *first = nd_swap_parameter_struct(btf, &parameters[0]);
    if (first && strcmp(first, "page") == 0) {
        target->probe = ND_SWAP_PROBE_PAGE;
        return 0;
    }
    if (first && strcmp(first, "folio") == 0) {
        target->probe = ND_SWAP_PROBE_FOLIO_FIRST;
        return 0;
    }
    if (first && strcmp(first, "swap_io_ctx") == 0 && nr_params == 2) {
        const char *second = nd_swap_parameter_struct(btf, &parameters[1]);
        if (second && strcmp(second, "folio") == 0) {
            target->probe = ND_SWAP_PROBE_FOLIO_SECOND;
            return 0;
        }
    }

    return -ENOTSUP;
}

static inline bool nd_swap_type_has_field(const struct btf *btf, int id, const char *name)
{
    if (id < 0)
        return false;
    const struct btf_type *type = btf__type_by_id(btf, id);
    if (!type || !(btf_is_struct(type) || btf_is_union(type)))
        return false;

    const struct btf_member *member = btf_members(type);
    for (unsigned int i = 0; i < btf_vlen(type); i++, member++) {
        if (member->name_off == 0) {
            if (nd_swap_type_has_field(btf, btf__resolve_type(btf, member->type), name))
                return true;
        } else if (strcmp(btf__name_by_offset(btf, member->name_off), name) == 0) {
            return true;
        }
    }
    return false;
}

static inline bool nd_swap_has_field(const struct btf *btf, const char *type, const char *field)
{
    return nd_swap_type_has_field(btf, btf__find_by_name_kind(btf, type, BTF_KIND_STRUCT), field);
}

static inline const char *nd_swap_cgroup_unavailable(const struct btf *btf, enum nd_swap_probe read,
                                                     enum nd_swap_probe write)
{
    if ((read == ND_SWAP_PROBE_PAGE || write == ND_SWAP_PROBE_PAGE) &&
        (!nd_swap_has_field(btf, "page", "memcg_data") || !nd_swap_has_field(btf, "page", "compound_head")))
        return "kernel BTF lacks the swap page charge fields";
    if ((read != ND_SWAP_PROBE_PAGE || write != ND_SWAP_PROBE_PAGE) && !nd_swap_has_field(btf, "folio", "memcg_data"))
        return "kernel BTF lacks the swap folio charge field";

    bool object_charge = nd_swap_has_field(btf, "uncharge_gather", "objcg");
    bool direct_charge = nd_swap_has_field(btf, "uncharge_gather", "memcg");
    if (object_charge == direct_charge)
        return "kernel BTF does not identify a supported folio charge layout";
    if (object_charge && !nd_swap_has_field(btf, "obj_cgroup", "memcg"))
        return "kernel BTF lacks the object cgroup's memory owner field";

    if (!nd_swap_has_field(btf, "mem_cgroup", "css") ||
        !nd_swap_has_field(btf, "cgroup_subsys_state", "cgroup") ||
        !nd_swap_has_field(btf, "cgroup", "root") ||
        !nd_swap_has_field(btf, "cgroup_root", "hierarchy_id") ||
        !nd_swap_has_field(btf, "cgroup", "kn") ||
        !nd_swap_has_field(btf, "kernfs_node", "id"))
        return "kernel BTF lacks the unified cgroup identity fields";

    return NULL;
}

#endif
