// SPDX-License-Identifier: GPL-3.0-or-later

#include "cgroup-internals.h"
#include "cgroup-snapshot-store.h"
#include "libnetdata/netipc/netipc_netdata.h"

#ifdef OS_LINUX

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
#include "collectors/collectors-ipc/ebpf-process-scopes.h"
#include <fcntl.h>
#include <linux/magic.h>
#include <poll.h>
#include <sys/vfs.h>
#endif

#define CGROUP_NETIPC_SERVICE_NAME "cgroups-snapshot"
#define CGROUP_NETIPC_WORKER_COUNT 2

static nipc_managed_server_t cgroup_netipc_server;
static ND_THREAD *cgroup_netipc_thread = NULL;

// find the cgroup.procs path for a given cgroup (v1 hierarchy)
// writes into path_buf, returns true if found
static bool cgroup_find_procs_path_v1(char *path_buf, size_t path_buf_size, const char *cg_id) {
    struct stat buf;

    snprintfz(path_buf, path_buf_size - 1, "%s%s/cgroup.procs", cgroup_cpuset_base, cg_id);
    if (stat(path_buf, &buf) == 0)
        return true;

    snprintfz(path_buf, path_buf_size - 1, "%s%s/cgroup.procs", cgroup_blkio_base, cg_id);
    if (stat(path_buf, &buf) == 0)
        return true;

    snprintfz(path_buf, path_buf_size - 1, "%s%s/cgroup.procs", cgroup_memory_base, cg_id);
    if (stat(path_buf, &buf) == 0)
        return true;

    path_buf[0] = '\0';
    return false;
}

static bool cgroup_stat_dir_under_base(const char *base, const char *cg_id, struct stat *st) {
    if (!base || !*base)
        return false;

    char path_buf[FILENAME_MAX + 1];
    snprintfz(path_buf, sizeof(path_buf) - 1, "%s%s", base, cg_id);
    return stat(path_buf, st) == 0;
}

static bool cgroup_stat_dir_v1(const char *cg_id, struct stat *st) {
    if (cgroup_stat_dir_under_base(cgroup_cpuacct_base, cg_id, st))
        return true;

    if (cgroup_stat_dir_under_base(cgroup_cpuset_base, cg_id, st))
        return true;

    if (cgroup_stat_dir_under_base(cgroup_blkio_base, cg_id, st))
        return true;

    if (cgroup_stat_dir_under_base(cgroup_memory_base, cg_id, st))
        return true;

    return false;
}

static int cgroup_snapshot_label_cb(
    const char *name, const char *value, RRDLABEL_SRC ls __maybe_unused, void *data) {
    cgroup_snapshot_entry_add_label((CGROUP_SNAPSHOT_ENTRY *)data, name, value);
    return 0;
}

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
static bool cgroup_scope_mount_stat(struct stat *st) {
    struct statfs fs;
    return cgroup_use_unified_cgroups && cgroup_unified_base &&
           statfs(cgroup_unified_base, &fs) == 0 && fs.f_type == CGROUP2_SUPER_MAGIC &&
           stat(cgroup_unified_base, st) == 0;
}

static uint64_t cgroup_scope_dir_id(const char *path, const struct stat *st) {
    // On 64-bit kernels with the process job's BTF tracepoints, kernfs
    // exposes the full ID as the inode. Narrow inodes omit the generation.
    if (sizeof(long) >= sizeof(uint64_t) && sizeof(st->st_ino) >= sizeof(uint64_t))
        return st->st_ino;

    union {
        struct file_handle handle;
        unsigned char storage[sizeof(struct file_handle) + sizeof(uint64_t)];
    } fh = { .handle.handle_bytes = sizeof(uint64_t) };
    uint64_t id = 0;
    int fd = open(path, O_PATH | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0)
        return 0;

    struct stat opened;
    int mount_id;
    if (fstat(fd, &opened) == 0 && opened.st_dev == st->st_dev && opened.st_ino == st->st_ino &&
        name_to_handle_at(fd, "", &fh.handle, &mount_id, AT_EMPTY_PATH) == 0 &&
        fh.handle.handle_bytes == sizeof(id))
        memcpy(&id, fh.handle.f_handle, sizeof(id));
    close(fd);
    return id;
}
#endif

static bool cgroup_snapshot_should_log_generation(uint64_t *last_logged_generation, uint64_t snapshot_generation) {
    uint64_t expected = __atomic_load_n(last_logged_generation, __ATOMIC_RELAXED);
    while (expected != snapshot_generation) {
        if (__atomic_compare_exchange_n(
                last_logged_generation,
                &expected,
                snapshot_generation,
                false,
                __ATOMIC_RELAXED,
                __ATOMIC_RELAXED))
            return true;
    }

    return false;
}

// Build the immutable snapshot store from cgroup_root and publish it. Called by
// the discovery thread right after the splice: discovery is the only writer of
// the fields read here and is not splicing again until next cycle, so this runs
// lock-free against the collection loop (which only reads its own metric fields)
// and moves the per-cgroup cgroup.procs stat() off the snapshot handler's hot
// path and off cgroup_root_mutex.
void cgroup_snapshot_rebuild_and_publish(void) {
    uint64_t generation = __atomic_load_n(&cgroup_discovery_generation, __ATOMIC_ACQUIRE);
    CGROUP_SNAPSHOT_BUILDER *sb = cgroup_snapshot_builder_create(generation, (size_t)cgroup_root_count);

    char name_buf[256];
    char path_buf[FILENAME_MAX + 1];

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
    struct stat scope_mount;
    bool has_scope_mount = cgroup_scope_mount_stat(&scope_mount);
#endif

    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        CGROUP_SNAPSHOT_ENTRY *e = cgroup_snapshot_builder_add_entry(sb, cg->id);
        if (!e)
            continue; // duplicate id, first wins

        const char *prefix = is_cgroup_systemd_service(cg) ? services_chart_id_prefix : cgroup_chart_id_prefix;
        snprintfz(name_buf, sizeof(name_buf) - 1, "%s%s", prefix, cg->chart_id);

        uint32_t enabled = cg->enabled;
        struct stat dir_st;
        bool has_dir_identity = false;
        if (cgroup_use_unified_cgroups) {
            struct stat st;
            snprintfz(path_buf, FILENAME_MAX, "%s%s/cgroup.procs", cgroup_unified_base, cg->id);
            if (stat(path_buf, &st) == -1) {
                path_buf[0] = '\0';
                enabled = 0;
            }

            char dir_path[FILENAME_MAX + 1];
            snprintfz(dir_path, sizeof(dir_path) - 1, "%s%s", cgroup_unified_base, cg->id);
            has_dir_identity = (stat(dir_path, &dir_st) == 0);

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
            bool classified = cg->processed && !cg->pending_renames;
            if (has_scope_mount && has_dir_identity && S_ISDIR(dir_st.st_mode) && path_buf[0] && cg->available &&
                dir_st.st_dev == scope_mount.st_dev && (enabled || !classified)) {
                e->scope_id = cgroup_scope_dir_id(dir_path, &dir_st);
                if (e->scope_id && classified) {
                    char chart_type[RRD_ID_LENGTH_MAX + 1];
                    e->scope_chart_name = string_strdupz(cgroup_chart_type(chart_type, cg));
                }
            }
#endif
        } else if (!cgroup_find_procs_path_v1(path_buf, sizeof(path_buf), cg->id)) {
            enabled = 0;
            has_dir_identity = cgroup_stat_dir_v1(cg->id, &dir_st);
        } else {
            has_dir_identity = cgroup_stat_dir_v1(cg->id, &dir_st);
        }

        e->known = (cg->processed && cg->pending_renames == 0);
        e->orchestrator = (uint16_t)cg->container_orchestrator;
        e->name = string_strdupz(cg->name ? cg->name : "");
        e->chart_name = string_strdupz(name_buf);
        e->hash = simple_hash(name_buf);
        e->options = cg->options;
        e->enabled = enabled;
        e->procs_path = string_strdupz(path_buf);
        if (has_dir_identity)
            cgroup_snapshot_entry_set_dir_identity(e, &dir_st);

        if (cg->chart_labels)
            rrdlabels_walkthrough_read(cg->chart_labels, cgroup_snapshot_label_cb, e);
    }

    cgroup_snapshot_store_publish(cgroup_snapshot_builder_finalize(sb));
}

// handler callback invoked by netipc worker threads when a client requests a snapshot
static bool cgroups_snapshot_handler(void *user __maybe_unused,
                                     const nipc_cgroups_req_t *request __maybe_unused,
                                     nipc_cgroups_builder_t *builder) {
    static uint64_t last_logged_zero_generation = 0;
    static uint64_t last_logged_truncated_generation = 0;

    const CGROUP_SNAPSHOT_STORE *store = cgroup_snapshot_store_acquire();

    uint64_t snapshot_generation = cgroup_snapshot_store_generation(store);
    nipc_cgroups_builder_set_header(builder, CONFIG_BOOLEAN_YES, snapshot_generation);

    size_t total = cgroup_snapshot_store_count(store);
    int count = 0;
    int enabled_count = 0;
    bool truncated = false;
    for (size_t i = 0; i < total && count < cgroup_root_max; i++, count++) {
        const CGROUP_SNAPSHOT_ENTRY *e = cgroup_snapshot_store_at(store, i);

        if (e->enabled)
            enabled_count++;

        nipc_error_t err = nipc_cgroups_builder_add(
            builder, e->hash, e->options, e->enabled,
            string2str(e->chart_name), string_strlen(e->chart_name),
            string2str(e->procs_path), string_strlen(e->procs_path));

        if (err == NIPC_ERR_OVERFLOW) {
            truncated = true;
            break; // buffer full — send what we have
        }
    }

    cgroup_snapshot_store_release();

    bool log_zero_generation = false;
    bool log_truncated_generation = false;

    if (count == 0 &&
        cgroup_snapshot_should_log_generation(&last_logged_zero_generation, snapshot_generation)) {
        log_zero_generation = true;
    }

    if (truncated &&
        cgroup_snapshot_should_log_generation(&last_logged_truncated_generation, snapshot_generation)) {
        log_truncated_generation = true;
    }

    if (log_zero_generation) {
        collector_info("CGROUP: netipc snapshot generation=%llu returned zero items",
                       (unsigned long long)snapshot_generation);
    }

    if (log_truncated_generation) {
        collector_error(
            "CGROUP: netipc snapshot generation=%llu truncated after %d items (%d enabled) due to response size limits",
            (unsigned long long)snapshot_generation,
            count,
            enabled_count);
    }

    return true;
}

// thread entry point for the netipc accept loop
static void cgroup_netipc_server_thread(void *arg) {
    nipc_server_run((nipc_managed_server_t *)arg);
}

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
static ND_THREAD *cgroup_scope_thread;

static void cgroup_scope_format_row(BUFFER *row, const CGROUP_SNAPSHOT_ENTRY *entry) {
    buffer_flush(row);
    buffer_json_initialize(row, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_uint64(row, "cgroup", entry->scope_id);
    if (!entry->scope_chart_name) {
        // Discovery can need several passes to resolve a Kubernetes container.
        buffer_json_member_add_boolean(row, "pending", true);
        buffer_json_finalize(row);
        return;
    }
    buffer_json_member_add_string(row, "id", string2str(entry->scope_chart_name));
    buffer_json_member_add_boolean(row, "service", entry->options & CGROUP_OPTIONS_SYSTEM_SLICE_SERVICE);
    buffer_json_member_add_object(row, "labels");
    for (uint16_t i = 0; i < entry->label_count; i++)
        buffer_json_member_add_string(row, string2str(entry->labels[i].key), string2str(entry->labels[i].value));
    buffer_json_finalize(row);
}

static int cgroup_scope_format_batch(
    BUFFER *packet, BUFFER *row, uint64_t generation, size_t *next, bool *complete) {
    static const char prefix[] = "{\"type\":\"cgroups\",\"rows\":[";
    static const char suffix[] = "]}";
    int status = 0;

    buffer_flush(packet);
    buffer_fast_strcat(packet, prefix, sizeof(prefix) - 1);
    // Release the store before sending so socket backpressure cannot stall discovery.
    const CGROUP_SNAPSHOT_STORE *store = cgroup_snapshot_store_acquire();
    if (cgroup_snapshot_store_generation(store) != generation) {
        cgroup_snapshot_store_release();
        return ESTALE;
    }

    size_t count = cgroup_snapshot_store_count(store);
    for (; *next < count; ++*next) {
        const CGROUP_SNAPSHOT_ENTRY *entry = cgroup_snapshot_store_at(store, *next);
        if (!entry->scope_id)
            continue;

        cgroup_scope_format_row(row, entry);
        size_t row_size = buffer_strlen(row);
        if (row_size > EBPF_SCOPE_PACKET_MAX - (sizeof(prefix) - 1) - (sizeof(suffix) - 1)) {
            status = EMSGSIZE;
            break;
        }

        bool has_rows = buffer_strlen(packet) > sizeof(prefix) - 1;
        if (buffer_strlen(packet) + has_rows + row_size + sizeof(suffix) - 1 > EBPF_SCOPE_PACKET_MAX)
            break;

        if (has_rows)
            buffer_putc(packet, ',');
        buffer_fast_strcat(packet, buffer_tostring(row), row_size);
    }
    *complete = *next == count;
    cgroup_snapshot_store_release();
    buffer_fast_strcat(packet, suffix, sizeof(suffix) - 1);
    return status;
}

static int cgroup_scope_send_packet(
    struct ebpf_scope_peer *peer, const char *packet, size_t length) {
    usec_t deadline = now_monotonic_usec() + USEC_PER_SEC;
    while (!nd_thread_signaled_to_cancel()) {
        if (ebpf_scope_send(peer, packet, length))
            return 0;
        int error = errno;
        if (peer->fd < 0 || (error != EAGAIN && error != EWOULDBLOCK))
            return error;
        if (now_monotonic_usec() >= deadline)
            return ETIMEDOUT;

        struct pollfd ready = { .fd = peer->fd, .events = POLLOUT };
        int rc = poll(&ready, 1, 50);
        if (rc < 0 && errno != EINTR)
            return errno;
        if (ready.revents & (POLLERR | POLLHUP | POLLNVAL))
            return EPIPE;
    }
    return ECANCELED;
}

static int cgroup_scope_send_snapshot(
    struct ebpf_scope_peer *peer, uint64_t generation, BUFFER *packet, BUFFER *row) {
    size_t next = 0;
    bool complete = false;
    while (!complete) {
        int status = cgroup_scope_format_batch(packet, row, generation, &next, &complete);
        if (status)
            return status;
        status = cgroup_scope_send_packet(peer, buffer_tostring(packet), buffer_strlen(packet));
        if (status)
            return status;
    }

    static const char end[] = "{\"type\":\"end\"}";
    return cgroup_scope_send_packet(peer, end, sizeof(end) - 1);
}

static void cgroup_scope_publish(void *arg __maybe_unused) {
    struct ebpf_scope_peer peer = EBPF_SCOPE_PEER_INITIALIZER;
    const time_t log_interval = 60;
    ERROR_LIMIT scope_send_errors = {
        .spinlock = SPINLOCK_INITIALIZER,
        .log_every = log_interval,
        .last_logged = now_boottime_sec() - log_interval,
    };
    uint64_t sent_peer = 0;
    uint64_t sent_generation = 0;
    BUFFER *packet = buffer_create(EBPF_SCOPE_PACKET_MAX, NULL);
    BUFFER *row = buffer_create(1024, NULL);
    heartbeat_t heartbeat;
    heartbeat_init(&heartbeat, USEC_PER_SEC);

    while (!nd_thread_signaled_to_cancel()) {
        if (ebpf_scope_connect(&peer, "cgroups")) {
            const CGROUP_SNAPSHOT_STORE *store = cgroup_snapshot_store_acquire();
            uint64_t generation = cgroup_snapshot_store_generation(store);
            cgroup_snapshot_store_release();

            if (generation && (sent_peer != peer.generation || sent_generation != generation)) {
                int status = cgroup_scope_send_snapshot(&peer, generation, packet, row);
                if (!status) {
                    sent_peer = peer.generation;
                    sent_generation = generation;
                }
                else {
                    // Dropping the connection discards any staged batches.
                    ebpf_scope_disconnect(&peer);
                    if (status != ESTALE && status != ECANCELED && !nd_thread_signaled_to_cancel()) {
                        errno_clear();
                        nd_log_limit(&scope_send_errors, NDLS_COLLECTORS, NDLP_WARNING,
                                     "CGROUP: process scope snapshot generation=%" PRIu64 " discarded: %s",
                                     generation, strerror(status));
                    }
                }
            }
        }
        heartbeat_next(&heartbeat);
    }

    ebpf_scope_disconnect(&peer);
    buffer_free(row);
    buffer_free(packet);
}
#endif

void cgroup_netipc_init(void) {
#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
    if (cgroup_use_unified_cgroups) {
        cgroup_scope_thread = nd_thread_create(
            "CGSCOPE", NETDATA_THREAD_OPTION_MANUAL_JOIN | NETDATA_THREAD_OPTION_DONT_LOG | NETDATA_THREAD_OPTION_NO_RETRY,
            cgroup_scope_publish, NULL);
    }
#endif

    uint64_t auth = netipc_auth_token();

    nipc_server_config_t config = {
        .supported_profiles = NIPC_PROFILE_BASELINE | NIPC_PROFILE_SHM_HYBRID | NIPC_PROFILE_SHM_FUTEX,
        .preferred_profiles = NIPC_PROFILE_SHM_FUTEX,
        .auth_token = auth,
    };

    nipc_cgroups_service_handler_t handler = {
        .handle = cgroups_snapshot_handler,
        .snapshot_max_items = 0, // auto-estimate from negotiated limits
        .user = NULL,
    };

    nipc_error_t err = nipc_server_init_typed(
        &cgroup_netipc_server,
        os_run_dir(true),
        CGROUP_NETIPC_SERVICE_NAME,
        &config,
        CGROUP_NETIPC_WORKER_COUNT,
        &handler);

    if (err != NIPC_OK) {
        collector_error("CGROUP: netipc server init failed (error %u), IPC sharing disabled", (unsigned int)err);
        return;
    }

    cgroup_netipc_thread = nd_thread_create(
        "P[cgroupsipc]", NETDATA_THREAD_OPTION_DONT_LOG_STARTUP,
        cgroup_netipc_server_thread, &cgroup_netipc_server);

    if (!cgroup_netipc_thread) {
        collector_error("CGROUP: failed to create netipc server thread");
        nipc_server_destroy(&cgroup_netipc_server);
        return;
    }

    collector_info("CGROUP: netipc server started on '%s/%s.sock'",
                   os_run_dir(true), CGROUP_NETIPC_SERVICE_NAME);
}

void cgroup_netipc_cleanup(void) {
#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
    if (cgroup_scope_thread) {
        nd_thread_signal_cancel(cgroup_scope_thread);
        nd_thread_join(cgroup_scope_thread);
        cgroup_scope_thread = NULL;
    }
#endif

    if (!cgroup_netipc_thread)
        return;

    nipc_server_stop(&cgroup_netipc_server);
    nd_thread_join(cgroup_netipc_thread);
    cgroup_netipc_thread = NULL;

    nipc_server_drain(&cgroup_netipc_server, 5000);
    nipc_server_destroy(&cgroup_netipc_server);

    collector_info("CGROUP: netipc server stopped");
}

#endif // OS_LINUX
