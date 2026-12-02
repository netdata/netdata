// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/bpf.h>
#include <bpf/libbpf.h>
#include "netdata_dcstat.skel.h"

#include "../percpu_array.h"
#include "../pidring/maps.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_dcstat_reader {
    struct netdata_dcstat *object;
    struct bpf_link *fast_link;
    struct bpf_link *slow_link;
    struct nd_percpu_u64_array global_scratch;
};

void nd_dcstat_close(struct nd_dcstat_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->slow_link);
    bpf_link__destroy(reader->fast_link);
    netdata_dcstat__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

static int probe_pid_ring(void)
{
    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0)
        return -EINVAL;

    // A valid ring-map request returns EINVAL when the kernel lacks the map type.
    // Unlike libbpf_probe_bpf_map_type(), this preserves permission and allocation errors.
    int fd = bpf_map_create(BPF_MAP_TYPE_RINGBUF, NULL, 0, 0, (uint32_t)page_size, NULL);
    if (fd < 0)
        return fd == -EINVAL ? 0 : fd;

    close(fd);
    return 1;
}

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids,
               int *events_fd, const char **operation)
{
    *events_fd = -1;
    *operation = "open /sys/kernel/btf/vmlinux";
    int btf_fd = open(kernel_btf_path, O_RDONLY | O_CLOEXEC);
    if (btf_fd < 0)
        return -errno;
    close(btf_fd);

    *operation = "allocate reader";
    struct nd_dcstat_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    const struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .btf_custom_path = kernel_btf_path,
        .bpf_token_path = "",
    };
    *operation = "open embedded dcstat CO-RE object";
    reader->object = netdata_dcstat__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct netdata_dcstat *object = reader->object;
    struct bpf_map *global = object->maps.dcstat_global;
    *operation = "validate dcstat_global map";
    if (!nd_percpu_u64_array_matches(global, ND_DCSTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_program *fast = object->progs.dc_host_fast;
    struct bpf_program *slow = object->progs.dc_host_slow;
    bool use_ring = false;
    bool use_map = false;
    if (collect_pids) {
        *operation = "probe support for dcstat PID ring buffers";
        status = probe_pid_ring();
        if (status < 0)
            goto fail;
        use_ring = status > 0;
        use_map = !use_ring;
        if (use_ring) {
            fast = object->progs.netdata_lookup_fast;
            slow = object->progs.netdata_d_lookup;
        } else {
            fast = object->progs.dc_map_fast;
            slow = object->progs.dc_map_slow;
        }
    }

    *operation = "select dcstat programs";
    status = nd_pid_ring_select_programs(object->obj, fast, slow);
    if (status)
        goto fail;

    struct bpf_map *events = object->maps.dc_events;
    status = nd_pid_ring_prepare_map(events, use_ring, operation);
    if (status)
        goto fail;

    struct bpf_map *pid = object->maps.dc_pid_counts;
    if (use_map) {
        *operation = "validate dc_pid_counts map";
        if (bpf_map__type(pid) != BPF_MAP_TYPE_HASH ||
            bpf_map__key_size(pid) != sizeof(uint32_t) ||
            bpf_map__value_size(pid) != sizeof(struct nd_dcstat_pid_counters) ||
            bpf_map__max_entries(pid) != ND_DCSTAT_PID_MAX_ROWS) {
            status = -EINVAL;
            goto fail;
        }
    } else {
        *operation = "exclude unused dc_pid_counts map";
        status = bpf_map__set_autocreate(pid, false);
        if (status)
            goto fail;
    }

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    if (use_ring)
        *operation = "load dcstat PID ring-buffer probes";
    else if (use_map)
        *operation = "load dcstat PID map probes";
    else
        *operation = "load dcstat host counters";
    status = netdata_dcstat__load(object);
    if (status)
        goto fail;

    if (use_ring) {
        *operation = "get PID ring map fd";
        status = bpf_map__fd(events);
        if (status < 0)
            goto fail;
        *events_fd = status;
    }

    *operation = "attach lookup_fast kprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(fast, false, lookup_fast);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->fast_link = link;

    *operation = "attach d_lookup kretprobe";
    link = bpf_program__attach_kprobe(slow, true, "d_lookup");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->slow_link = link;

    *out = reader;
    return 0;

fail:
    nd_dcstat_close(reader);
    return status;
}

int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key)
{
    struct nd_dcstat_snapshot snapshot;
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->object->maps.dcstat_global,
                                        snapshot.counters, ND_DCSTAT_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

int nd_dcstat_read_pid_batch(struct nd_dcstat_reader *reader, uint32_t cursor, struct nd_dcstat_pid_batch *batch)
{
    struct bpf_map *map = reader->object->maps.dc_pid_counts;
    batch->count = 0;
    batch->done = false;
    for (size_t i = 0; i < ND_DCSTAT_PID_BATCH_SIZE; i++) {
        struct nd_dcstat_pid_entry *item = &batch->items[i];
        batch->operation = "get next dc_pid_counts key after";
        batch->key = cursor;
        int status = bpf_map__get_next_key(map, cursor ? &cursor : NULL, &item->pid, sizeof(item->pid));
        if (status == -ENOENT) {
            batch->done = true;
            break;
        }
        if (status)
            return status;

        cursor = item->pid;
        batch->operation = "read dc_pid_counts key";
        batch->key = cursor;
        status = nd_dcstat_read_pid(reader, cursor, &item->counters);
        // A missing value is an incomplete scan. Only get-next can signal completion.
        if (status)
            return status;
        batch->count++;
    }
    return 0;
}

int nd_dcstat_read_pid(struct nd_dcstat_reader *reader, uint32_t pid, struct nd_dcstat_pid_counters *out)
{
    return bpf_map__lookup_elem(reader->object->maps.dc_pid_counts, &pid, sizeof(pid), out, sizeof(*out), 0);
}

int nd_dcstat_delete_pid(struct nd_dcstat_reader *reader, uint32_t pid)
{
    int status = bpf_map__delete_elem(reader->object->maps.dc_pid_counts, &pid, sizeof(pid), 0);
    return status == -ENOENT ? 0 : status;
}
