// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/libbpf.h>
#include "dc_buffer.skel.h"

#include "../percpu_array.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

enum nd_dcstat_controller {
    ND_DCSTAT_APPS_ENABLED = 0,
    ND_DCSTAT_APPS_LEVEL = 1,
    ND_DCSTAT_CONTROLLER_ENTRIES = 6,
};
static const uint64_t apps_level_all = 2;
enum { ND_DCSTAT_PID_ACTION_SLOW_MISS = 2 };

// The released dc_buffer object reserves a 48-byte payload. Only read the
// monotonic event time, process TGID and action needed for the PID counters.
struct nd_dcstat_wire_event {
    uint64_t time;
    uint32_t tid;
    uint32_t tgid;
    uint8_t ignored[24];
    uint8_t action;
    uint8_t padding[7];
};
_Static_assert(sizeof(struct nd_dcstat_wire_event) == 48, "dcstat event payload size");
_Static_assert(offsetof(struct nd_dcstat_wire_event, tgid) == 12, "dcstat TGID offset");
_Static_assert(offsetof(struct nd_dcstat_wire_event, action) == 40, "dcstat action offset");

struct nd_dcstat_pid_ring {
    struct ring_buffer *buffer;
    int fd;
    int count;
    struct nd_dcstat_pid_event batch[ND_DCSTAT_PID_BATCH_SIZE];
};

struct nd_dcstat_reader {
    struct dc_buffer_bpf *object;
    struct nd_percpu_u64_array global_scratch;
    struct nd_dcstat_pid_ring *pid_ring;
};

void nd_dcstat_close(struct nd_dcstat_reader *reader)
{
    if (!reader)
        return;

    if (reader->pid_ring) {
        ring_buffer__free(reader->pid_ring->buffer);
        free(reader->pid_ring);
    }
    dc_buffer_bpf__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

static int nd_dcstat_pid_event(void *context, void *data, size_t size)
{
    struct nd_dcstat_pid_ring *ring = context;
    const struct nd_dcstat_wire_event *event = data;
    if (size != sizeof(*event) || event->action > ND_DCSTAT_PID_ACTION_SLOW_MISS || ring->count == ND_DCSTAT_PID_BATCH_SIZE)
        return -EPROTO;

    if (event->tgid) {
        ring->batch[ring->count++] = (struct nd_dcstat_pid_event){
            .time = event->time,
            .tgid = event->tgid,
            .action = event->action,
        };
    }
    return 0;
}

static int nd_dcstat_set_controller(struct nd_dcstat_reader *reader, uint32_t key, uint64_t value)
{
    const struct nd_percpu_u64_array *scratch = &reader->global_scratch;
    for (int cpu = 0; cpu < scratch->cpu_count; cpu++)
        scratch->cpu_values[cpu] = value;

    return bpf_map__update_elem(reader->object->maps.dcstat_ctrl, &key, sizeof(key), scratch->cpu_values,
                                (size_t)scratch->cpu_count * sizeof(*scratch->cpu_values), BPF_ANY);
}

static int nd_dcstat_enable_pids(struct nd_dcstat_reader *reader, const char **operation)
{
    *operation = "allocate PID ring reader";
    reader->pid_ring = calloc(1, sizeof(*reader->pid_ring));
    if (!reader->pid_ring)
        return -ENOMEM;

    struct nd_dcstat_pid_ring *ring = reader->pid_ring;
    *operation = "open dc_events ring buffer";
    ring->fd = bpf_map__fd(reader->object->maps.dc_events);
    if (ring->fd < 0)
        return ring->fd;
    ring->buffer = ring_buffer__new(ring->fd, nd_dcstat_pid_event, ring, NULL);
    if (!ring->buffer)
        return -errno;

    *operation = "set dcstat_ctrl apps level";
    int status = nd_dcstat_set_controller(reader, ND_DCSTAT_APPS_LEVEL, apps_level_all);
    if (status)
        return status;

    *operation = "enable dcstat_ctrl PID events";
    return nd_dcstat_set_controller(reader, ND_DCSTAT_APPS_ENABLED, 1);
}

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids, const char **operation)
{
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
    *operation = "open embedded ring-buffer CO-RE object";
    reader->object = dc_buffer_bpf__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct dc_buffer_bpf *object = reader->object;
    struct bpf_map *global = object->maps.dcstat_global;
    *operation = "validate dcstat_global map";
    if (!nd_percpu_u64_array_matches(global, ND_DCSTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *events = object->maps.dc_events;
    *operation = "validate dc_events ring map";
    if (!events || bpf_map__type(events) != BPF_MAP_TYPE_RINGBUF) {
        status = -EINVAL;
        goto fail;
    }

    if (collect_pids) {
        *operation = "validate dcstat_ctrl map";
        if (!nd_percpu_u64_array_matches(object->maps.dcstat_ctrl, ND_DCSTAT_CONTROLLER_ENTRIES)) {
            status = -EINVAL;
            goto fail;
        }
    } else {
        *operation = "size inactive dc_events ring buffer";
        long page_size = sysconf(_SC_PAGESIZE);
        if (page_size <= 0 || page_size > UINT32_MAX) {
            status = -EINVAL;
            goto fail;
        }

        // The verifier requires a ring when the zero-initialized controller
        // disables app events. The kernel requires at least one page.
        status = bpf_map__set_max_entries(events, (uint32_t)page_size);
        if (status)
            goto fail;
    }

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    *operation = "load embedded ring-buffer CO-RE object";
    status = dc_buffer_bpf__load(object);
    if (status)
        goto fail;

    if (collect_pids) {
        status = nd_dcstat_enable_pids(reader, operation);
        if (status)
            goto fail;
    }

    *operation = "attach lookup_fast kprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(object->progs.netdata_lookup_fast_buffer, false, lookup_fast);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_lookup_fast_buffer = link;

    *operation = "attach d_lookup kretprobe";
    link = bpf_program__attach_kprobe(object->progs.netdata_d_lookup_buffer, true, "d_lookup");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_d_lookup_buffer = link;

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

int nd_dcstat_read_pids(struct nd_dcstat_reader *reader, const struct nd_dcstat_pid_event **out)
{
    struct nd_dcstat_pid_ring *ring = reader->pid_ring;
    struct pollfd wait = {.fd = ring->fd, .events = POLLIN};
    // Return to Go at least every 100 ms while idle to observe cancellation.
    int ready = poll(&wait, 1, 100);
    if (ready < 0)
        return errno == EINTR ? 0 : -errno;
    if (!ready)
        return 0;
    if (wait.revents & (POLLERR | POLLHUP | POLLNVAL))
        return -EIO;

    ring->count = 0;
    int status = ring_buffer__consume_n(ring->buffer, ND_DCSTAT_PID_BATCH_SIZE);
    if (status < 0)
        return status;

    // A reserved but uncommitted record can make the map readable. Briefly
    // yield before retrying instead of spinning on a blocked head.
    if (!status)
        poll(NULL, 0, 1);

    *out = ring->batch;
    return ring->count;
}
