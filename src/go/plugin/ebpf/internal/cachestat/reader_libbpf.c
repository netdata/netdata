// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

/*
 * Base CO-RE loader adapted from the shipped Go eBPF cachestat
 * libbpfloader at 3eff8fb9b385d90a924d5541081be8c9dd7775a3.
 */

#include <errno.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include <bpf/libbpf.h>
#include "cachestat.skel.h"

#include "../percpu_array.h"
#include "reader_libbpf.h"

#if ND_CACHESTAT_HAS_HOST_OBJECT
#include "netdata_cachestat_host.skel.h"
#endif

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

// cstat_ctrl keys and the per-TID apps level in the pinned base CO-RE object.
enum nd_cachestat_controller {
    ND_CACHESTAT_APPS_ENABLED = 0,
    ND_CACHESTAT_APPS_LEVEL = 1,
    ND_CACHESTAT_CONTROLLER_ENTRIES = 6,
};

static const uint64_t apps_level_all = 2;

// netdata_cachestat_t in the pinned base CO-RE object's cstat_pid map.
// The final four bytes pad the value to the kernel's 8-byte per-CPU stride.
struct nd_cachestat_pid_value {
    uint64_t ct;
    uint32_t tgid;
    uint32_t uid;
    uint32_t gid;
    char name[16];
    uint32_t add_to_page_cache_lru;
    uint32_t mark_page_accessed;
    uint32_t account_page_dirtied;
    uint32_t mark_buffer_dirty;
    uint32_t padding;
};

struct nd_cachestat_reader {
    struct cachestat_bpf *base;
#if ND_CACHESTAT_HAS_HOST_OBJECT
    struct netdata_cachestat_host *host;
#endif
    struct bpf_map *global;
    struct bpf_link *links[ND_CACHESTAT_COUNTERS];
    struct nd_percpu_u64_array global_scratch;
    struct nd_cachestat_pid_value *pid_cpu_values;
    struct nd_cachestat_pid_snapshot *pid_items;
};

void nd_cachestat_close(struct nd_cachestat_reader *reader)
{
    if (!reader)
        return;

    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++)
        bpf_link__destroy(reader->links[i]);

    cachestat_bpf__destroy(reader->base);
#if ND_CACHESTAT_HAS_HOST_OBJECT
    netdata_cachestat_host__destroy(reader->host);
#endif
    free(reader->global_scratch.cpu_values);
    free(reader->pid_cpu_values);
    free(reader->pid_items);
    free(reader);
}

static int open_object(struct nd_cachestat_reader *reader, enum nd_cachestat_mode mode,
                       struct bpf_object_skeleton **skeleton, const char **operation)
{
    struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .bpf_token_path = "",
    };

#if ND_CACHESTAT_HAS_HOST_OBJECT
    if (mode == ND_CACHESTAT_HOST_COUNTERS) {
        *operation = "open embedded host counters";
        reader->host = netdata_cachestat_host__open_opts(&options);
        if (!reader->host)
            return -errno;
        *skeleton = reader->host->skeleton;
        reader->global = reader->host->maps.cstat_global;
        return 0;
    }
#endif

    *operation = "open /sys/kernel/btf/vmlinux";
    int btf_fd = open(kernel_btf_path, O_RDONLY | O_CLOEXEC);
    if (btf_fd < 0)
        return -errno;
    close(btf_fd);

    *operation = "open embedded CO-RE object";
    options.btf_custom_path = kernel_btf_path;
    reader->base = cachestat_bpf__open_opts(&options);
    if (!reader->base)
        return -errno;
    *skeleton = reader->base->skeleton;
    reader->global = reader->base->maps.cstat_global;
    return 0;
}

int nd_cachestat_open(struct nd_cachestat_reader **out,
                     const struct nd_cachestat_probe probes[ND_CACHESTAT_COUNTERS],
                     enum nd_cachestat_mode mode,
                     struct nd_cachestat_open_error *failure)
{
    *failure = (struct nd_cachestat_open_error){.operation = "allocate reader", .probe_index = -1};
    struct nd_cachestat_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    struct bpf_object_skeleton *skeleton;
    int status = open_object(reader, mode, &skeleton, &failure->operation);
    if (status)
        goto fail;

    struct bpf_object *object = *skeleton->obj;
    struct bpf_program *program;
    failure->operation = "disable autoload of unselected programs";
    bpf_object__for_each_program(program, object) {
        status = bpf_program__set_autoload(program, false);
        if (status)
            goto fail;
    }

    failure->operation = "select embedded program";
    struct bpf_program *selected[ND_CACHESTAT_COUNTERS];
    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++) {
        failure->probe_index = i;
        selected[i] = bpf_object__find_program_by_name(object, probes[i].program);
        if (!selected[i] || bpf_program__type(selected[i]) != BPF_PROG_TYPE_KPROBE) {
            status = -EINVAL;
            goto fail;
        }
        status = bpf_program__set_autoload(selected[i], true);
        if (status)
            goto fail;
    }

    failure->probe_index = -1;
    failure->operation = "validate cstat_global map";
    if (!nd_percpu_u64_array_matches(reader->global, ND_CACHESTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *pid = reader->base ? reader->base->maps.cstat_pid : NULL;
    struct bpf_map *controller = reader->base ? reader->base->maps.cstat_ctrl : NULL;
    if (mode == ND_CACHESTAT_BASE_PID) {
        failure->operation = "validate cstat_pid map";
        if (bpf_map__type(pid) != BPF_MAP_TYPE_PERCPU_HASH ||
            bpf_map__key_size(pid) != sizeof(uint32_t) ||
            bpf_map__value_size(pid) != sizeof(struct nd_cachestat_pid_value) ||
            bpf_map__max_entries(pid) == 0) {
            status = -EINVAL;
            goto fail;
        }

        failure->operation = "validate cstat_ctrl map";
        if (bpf_map__type(controller) != BPF_MAP_TYPE_ARRAY ||
            bpf_map__key_size(controller) != sizeof(uint32_t) ||
            bpf_map__value_size(controller) != sizeof(uint64_t) ||
            bpf_map__max_entries(controller) != ND_CACHESTAT_CONTROLLER_ENTRIES) {
            status = -EINVAL;
            goto fail;
        }
    } else if (mode == ND_CACHESTAT_BASE_HOST) {
        // The verifier still needs a map when the controller keeps PID collection disabled.
        failure->operation = "size inactive cstat_pid map";
        status = bpf_map__set_max_entries(pid, 1);
        if (status)
            goto fail;
    }

    status = nd_percpu_u64_array_init(&reader->global_scratch, &failure->operation);
    if (status)
        goto fail;

    if (mode == ND_CACHESTAT_BASE_PID) {
        failure->operation = "allocate cstat_pid read buffers";
        reader->pid_cpu_values = calloc(reader->global_scratch.cpu_count, sizeof(*reader->pid_cpu_values));
        reader->pid_items = calloc(bpf_map__max_entries(pid), sizeof(*reader->pid_items));
        if (!reader->pid_cpu_values || !reader->pid_items) {
            status = -ENOMEM;
            goto fail;
        }
    }

    failure->operation = "load page-cache probes";
    status = bpf_object__load_skeleton(skeleton);
    if (status)
        goto fail;

    if (mode == ND_CACHESTAT_BASE_PID) {
        failure->operation = "set cstat_ctrl apps level";
        uint32_t key = ND_CACHESTAT_APPS_LEVEL;
        status = bpf_map__update_elem(controller, &key, sizeof(key), &apps_level_all, sizeof(apps_level_all), BPF_ANY);
        if (status)
            goto fail;

        failure->operation = "enable cstat_ctrl PID collection";
        key = ND_CACHESTAT_APPS_ENABLED;
        uint64_t enabled = 1;
        status = bpf_map__update_elem(controller, &key, sizeof(key), &enabled, sizeof(enabled), BPF_ANY);
        if (status)
            goto fail;
    }

    failure->operation = "attach kprobe";
    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++) {
        failure->probe_index = i;
        struct bpf_link *link = bpf_program__attach_kprobe(selected[i], false, probes[i].target);
        status = libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[i] = link;
    }

    *out = reader;
    return 0;

fail:
    nd_cachestat_close(reader);
    return status;
}

int nd_cachestat_read(struct nd_cachestat_reader *reader, struct nd_cachestat_snapshot *out, uint32_t *failed_key)
{
    struct nd_cachestat_snapshot snapshot;
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->global,
                                        snapshot.counters, ND_CACHESTAT_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

static bool reduce_pid(uint32_t tid, const struct nd_cachestat_pid_value *values, int cpu_count,
                       struct nd_cachestat_pid_snapshot *out)
{
    struct nd_cachestat_pid_snapshot item = {.tid = tid};
    for (int cpu = 0; cpu < cpu_count; cpu++) {
        const struct nd_cachestat_pid_value *slot = &values[cpu];
        // Only the creating CPU writes metadata. Sibling slots can have counters
        // even while their ct and tgid are both zero.
        if (slot->ct || slot->tgid) {
            if (!slot->ct || !slot->tgid)
                return false;
            if (!item.created) {
                item.created = slot->ct;
                item.tgid = slot->tgid;
                memcpy(item.comm, slot->name, sizeof(item.comm));
            } else if (item.created != slot->ct || item.tgid != slot->tgid ||
                       memcmp(item.comm, slot->name, sizeof(item.comm)) != 0) {
                return false;
            }
        }

        item.snapshot.counters[ND_CACHESTAT_ADDED] += slot->add_to_page_cache_lru;
        item.snapshot.counters[ND_CACHESTAT_ACCESSED] += slot->mark_page_accessed;
        item.snapshot.counters[ND_CACHESTAT_ACCOUNT_DIRTIED] += slot->account_page_dirtied;
        item.snapshot.counters[ND_CACHESTAT_BUFFER_DIRTY] += slot->mark_buffer_dirty;
    }

    if (!item.created)
        return false;
    *out = item;
    return true;
}

int nd_cachestat_read_pids(struct nd_cachestat_reader *reader, struct nd_cachestat_pid_read *result)
{
    *result = (struct nd_cachestat_pid_read){.operation = "read cstat_pid with PID collection disabled"};
    if (!reader->pid_items)
        return -EOPNOTSUPP;

    struct bpf_map *map = reader->base->maps.cstat_pid;
    const uint32_t max_entries = bpf_map__max_entries(map);
    const size_t values_size = (size_t)reader->global_scratch.cpu_count * sizeof(*reader->pid_cpu_values);
    uint32_t current, next;
    const uint32_t *cursor = NULL;
    size_t count = 0;
    for (uint32_t visited = 0;; visited++) {
        result->operation = "get next cstat_pid key after";
        result->key = cursor ? current : 0;
        int status = bpf_map__get_next_key(map, cursor, &next, sizeof(next));
        if (status == -ENOENT)
            break;
        if (status)
            return status;
        if (visited == max_entries) {
            result->operation = "exceeded cstat_pid map capacity after key";
            return -EOVERFLOW;
        }

        current = next;
        cursor = &current;
        if (current == 0)
            continue; // The idle task has no userspace PID.

        result->operation = "read cstat_pid key";
        result->key = current;
        status = bpf_map__lookup_elem(map, &current, sizeof(current), reader->pid_cpu_values, values_size, 0);
        if (status)
            return status;

        if (reduce_pid(current, reader->pid_cpu_values, reader->global_scratch.cpu_count, &reader->pid_items[count]))
            count++;
    }

    result->items = reader->pid_items;
    result->count = count;
    return 0;
}

int nd_cachestat_delete_tid(struct nd_cachestat_reader *reader, uint32_t tid)
{
    if (!reader->pid_items)
        return -EOPNOTSUPP;

    int status = bpf_map__delete_elem(reader->base->maps.cstat_pid, &tid, sizeof(tid), 0);
    return status == -ENOENT ? 0 : status;
}
