// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_VFS_NATIVE_IMAGE_LIFETIME_H
#define NETDATA_GO_EBPF_VFS_NATIVE_IMAGE_LIFETIME_H

#include <errno.h>
#include <stdbool.h>
#include <string.h>

#include <bpf/btf.h>
#include <bpf/libbpf.h>

enum {
    ND_VFS_IMAGE_LIFETIME_EXIT,
    ND_VFS_IMAGE_LIFETIME_EXEC,
    ND_VFS_IMAGE_LIFETIME_COUNT,
};

struct nd_vfs_image_lifetime {
    const char *targets[ND_VFS_IMAGE_LIFETIME_COUNT];
    const char *names[ND_VFS_IMAGE_LIFETIME_COUNT];
    struct bpf_program *programs[ND_VFS_IMAGE_LIFETIME_COUNT];
};

static inline const struct btf_type *nd_vfs_resolved_type(const struct btf *btf, unsigned int id)
{
    int resolved = btf__resolve_type(btf, id);
    return resolved > 0 ? btf__type_by_id(btf, resolved) : NULL;
}

static inline bool nd_vfs_lifetime_matches(const struct btf *btf, const char *name, const char *first_pointee,
                                           unsigned int count, bool returns_int)
{
    int id = btf__find_by_name_kind(btf, name, BTF_KIND_FUNC);
    if (id < 0)
        return false;

    const struct btf_type *function = btf__type_by_id(btf, id);
    const struct btf_type *proto = btf__type_by_id(btf, function->type);
    if (!proto || !btf_is_func_proto(proto) || btf_vlen(proto) != count)
        return false;

    const struct btf_param *parameter = btf_params(proto);
    const struct btf_type *arg = nd_vfs_resolved_type(btf, parameter[0].type);
    if (!arg || !btf_is_ptr(arg))
        return false;

    const struct btf_type *pointee = nd_vfs_resolved_type(btf, arg->type);
    const char *type_name = pointee ? btf__name_by_offset(btf, pointee->name_off) : NULL;
    if (!type_name || strcmp(type_name, first_pointee))
        return false;
    if (count == 2) {
        arg = nd_vfs_resolved_type(btf, parameter[1].type);
        if (!arg || !btf_is_ptr(arg))
            return false;
    }
    if (!returns_int)
        return proto->type == 0;

    const struct btf_type *result = nd_vfs_resolved_type(btf, proto->type);
    return result && btf_is_int(result) && result->size == 4 && btf_int_bits(result) == 32 &&
           btf_int_offset(result) == 0 && btf_int_encoding(result) == BTF_INT_SIGNED;
}

static inline int nd_vfs_resolve_image_lifetime(const struct btf *btf, struct nd_vfs_image_lifetime *lifetime,
                                                const char **target_name)
{
    const char *exit_target = "sched_autogroup_exit";
    const char *exit_program = "vfs_image_signal_free";
    if (!nd_vfs_lifetime_matches(btf, exit_target, "signal_struct", 1, false)) {
        exit_target = "kmem_cache_free";
        exit_program = "vfs_image_slab_free";
        if (!nd_vfs_lifetime_matches(btf, exit_target, "kmem_cache", 2, false)) {
            *target_name = exit_target;
            return -EOPNOTSUPP;
        }
    }

    const char *exec_target = "begin_new_exec";
    if (!nd_vfs_lifetime_matches(btf, exec_target, "linux_binprm", 1, true)) {
        *target_name = exec_target;
        return -EOPNOTSUPP;
    }

    lifetime->targets[ND_VFS_IMAGE_LIFETIME_EXIT] = exit_target;
    lifetime->names[ND_VFS_IMAGE_LIFETIME_EXIT] = exit_program;
    lifetime->targets[ND_VFS_IMAGE_LIFETIME_EXEC] = exec_target;
    lifetime->names[ND_VFS_IMAGE_LIFETIME_EXEC] = "vfs_image_exec";
    return 0;
}

static inline int nd_vfs_select_image_lifetime(struct bpf_object *object, struct nd_vfs_image_lifetime *lifetime,
                                               const char **target_name)
{
    for (unsigned int i = 0; i < ND_VFS_IMAGE_LIFETIME_COUNT; i++) {
        *target_name = lifetime->targets[i];
        struct bpf_program *program = bpf_object__find_program_by_name(object, lifetime->names[i]);
        if (!program)
            return -ENOENT;
        int status = bpf_program__set_autoload(program, true);
        if (status)
            return status;
        status = bpf_program__set_attach_target(program, 0, *target_name);
        if (status)
            return status;
        lifetime->programs[i] = program;
    }
    *target_name = NULL;
    return 0;
}

#endif
