// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <string.h>

#include <bpf/btf.h>

#include "../bpf_object.h"
#include "counters.h"
#include "netdata_oomkill.elf.h"
#include "reader_libbpf.h"

struct nd_oomkill_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *filter;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *mark_link;
    struct bpf_link *witness_link;
    struct nd_scope_reader scope;
};

static const struct btf_type *resolved_type(const struct btf *btf, unsigned int id)
{
    int resolved = btf__resolve_type(btf, id);
    return resolved > 0 ? btf__type_by_id(btf, resolved) : NULL;
}

static bool tracepoint_has_victim(const struct btf *btf, unsigned int id)
{
    const struct btf_type *callback = resolved_type(btf, id);
    if (!callback || !btf_is_ptr(callback))
        return false;
    const struct btf_type *proto = btf__type_by_id(btf, callback->type);
    if (!proto || !btf_is_func_proto(proto) || btf_vlen(proto) < 2)
        return false;

    // The first callback parameter is private data, omitted from the BPF context.
    const struct btf_param *params = btf_params(proto);
    const struct btf_type *argument = resolved_type(btf, params[1].type);
    if (!argument || !btf_is_ptr(argument))
        return false;
    const struct btf_type *victim = resolved_type(btf, argument->type);
    if (!victim || !btf_is_struct(victim))
        return false;
    const char *name = btf__name_by_offset(btf, victim->name_off);
    return name && strcmp(name, "task_struct") == 0;
}

int nd_oomkill_validate_scoped_target(const char **operation)
{
    *operation = "read running-kernel BTF";
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int status = (int)libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "find oom/mark_victim tracepoint in running-kernel BTF";
    int id = btf__find_by_name_kind(btf, "btf_trace_mark_victim", BTF_KIND_TYPEDEF);
    if (id < 0) {
        status = id;
    } else if (!tracepoint_has_victim(btf, id)) {
        *operation = "oom/mark_victim requires a victim task_struct pointer "
                     "(disable collect_pids for host-only collection)";
        status = -EOPNOTSUPP;
    }
    btf__free(btf);
    return status;
}

void nd_oomkill_close(struct nd_oomkill_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->mark_link);
    bpf_link__destroy(reader->witness_link);
    nd_scope_reader_close(&reader->scope);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_oomkill_open(struct nd_oomkill_reader **out, bool scoped, bool witness,
                    const char **operation, bool *retry_without_witness)
{
    *retry_without_witness = false;
    *operation = "allocate OOM victim reader";
    struct nd_oomkill_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded OOM victim probes";
    reader->object = nd_bpf_object_open(netdata_oomkill_elf, sizeof(netdata_oomkill_elf), "netdata_oomkill");
    int status = (int)libbpf_get_error(reader->object);
    if (status)
        goto fail;

    *operation = "find OOM victim programs";
    struct bpf_program *host = bpf_object__find_program_by_name(reader->object, "oomkill_mark_victim");
    struct bpf_program *scope = bpf_object__find_program_by_name(reader->object, "oomkill_scoped_mark_victim");
    struct bpf_program *proc = bpf_object__find_program_by_name(reader->object, "oomkill_proc_witness");
    if (!host || !scope || !proc) {
        status = -ENOENT;
        goto fail;
    }
    *operation = "configure OOM victim programs";
    status = bpf_program__set_autoload(scoped ? host : scope, false);
    if (!status)
        status = bpf_program__set_autoload(proc, witness);
    if (status)
        goto fail;

    *operation = "validate oomkill_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "oomkill_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_OOMKILL_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    struct bpf_map *events = NULL;
    if (scoped) {
        *operation = "validate scoped OOM victim maps";
        events = bpf_object__find_map_by_name(reader->object, "oomkill_events");
        reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "oomkill_scoped_counts");
        reader->filter = bpf_object__find_map_by_name(reader->object, "oomkill_reader_filter");
        if (!events || !reader->filter || !nd_percpu_u64_array_matches(reader->scoped_counts, ND_PROCESS_SCOPE_COUNTERS)) {
            status = -EINVAL;
            goto fail;
        }
    }
    *operation = "configure OOM victim map creation";
    struct bpf_map *map;
    bpf_object__for_each_map(map, reader->object) {
        bool create = map == reader->counts || map == events || map == reader->scoped_counts ||
                      (witness && map == reader->filter);
        status = bpf_map__set_autocreate(map, create);
        if (status)
            goto fail;
    }

    // Keep map creation and other shared setup outside the witness fallback.
    *operation = "prepare OOM victim BPF object";
    status = bpf_object__prepare(reader->object);
    if (status)
        goto fail;

    *operation = witness ? "load OOM victim and proc witness probes" : "load OOM victim probe";
    status = bpf_object__load(reader->object);
    if (status) {
        *retry_without_witness = witness && status != -ENOMEM;
        goto fail;
    }

    if (scoped) {
        status = nd_scope_reader_open(&reader->scope, events, ND_PROCESS_EVENT_OOM_VICTIM, operation);
        if (status)
            goto fail;
    }
    if (witness) {
        *operation = "attach proc_tgid_stat witness";
        struct bpf_link *link = bpf_program__attach_trace(proc);
        status = (int)libbpf_get_error(link);
        if (status) {
            *retry_without_witness = status != -ENOMEM;
            goto fail;
        }
        reader->witness_link = link;
    }

    *operation = "attach oom/mark_victim tracepoint";
    struct bpf_link *link = scoped ? bpf_program__attach_trace(scope) :
                                    bpf_program__attach_raw_tracepoint(host, "mark_victim");
    status = (int)libbpf_get_error(link);
    if (status)
        goto fail;
    reader->mark_link = link;

    *out = reader;
    return 0;

fail:
    nd_oomkill_close(reader);
    return status;
}

int nd_oomkill_read(struct nd_oomkill_reader *reader, uint64_t *total)
{
    uint32_t failed_key;
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, total, ND_OOMKILL_COUNTERS, &failed_key);
}

int nd_oomkill_drain(struct nd_oomkill_reader *reader, struct nd_scope_batch *batch)
{
    return nd_scope_reader_drain(&reader->scope, &reader->scratch, reader->scoped_counts, batch);
}

int nd_oomkill_set_witness_reader(struct nd_oomkill_reader *reader, uint32_t pidns, uint32_t tid)
{
    return nd_scope_set_witness_reader(reader->witness_link, reader->filter, pidns, tid);
}
