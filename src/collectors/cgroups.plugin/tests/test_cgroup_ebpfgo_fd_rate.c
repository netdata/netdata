// SPDX-License-Identifier: GPL-3.0-or-later

#include <stdio.h>

#include "../cgroup_ebpfgo_fd.c"

static struct cgroup container;
static struct cgroup service;
struct cgroup *cgroup_root = &container;
int cgroup_update_every = 1;

static struct ebpf_pid_stat fd_row = {.pid = 42};
static struct ebpf_pid_stat service_row = {.pid = 43};
static const struct ebpf_pid_stat *published_row;

const struct ebpf_pid_stat *cgroup_ebpfgo_shared_memory_lookup(pid_t pid)
{
    if (published_row && pid == (pid_t)service_row.pid)
        return &service_row;
    return pid == (pid_t)fd_row.pid ? published_row : NULL;
}

struct chart_sink {
    RRDSET chart;
    unsigned int definitions;
    unsigned int updates;
    unsigned int obsoletions;
    collected_number value;
};

static struct chart_sink charts[2][4];
static const char *chart_ids[] = {"fd_open", "fd_close", "fd_open_error", "fd_close_error"};

void cgroup_ebpfgo_update_single_chart(
    struct cgroup *cg, RRDSET **chart_ptr, const char *chart_id, const char *title __maybe_unused,
    const char *family, const char *context, const char *dimension, const char *units,
    int priority __maybe_unused, collected_number divisor, collected_number value)
{
    bool is_service = is_cgroup_systemd_service(cg);
    size_t index = 0;
    while (index < _countof(chart_ids) && strcmp(chart_id, chart_ids[index]))
        index++;
    char expected_context[64];
    snprintf(expected_context, sizeof(expected_context), "%s.%s", is_service ? "systemd.service" : "cgroup", chart_id);
    if (index == _countof(chart_ids) || strcmp(context, expected_context) || strcmp(family, "file_access") ||
        strcmp(units, "calls/s") || strcmp(dimension, "calls") || divisor != CGROUP_EBPFGO_FD_RATE_SCALE)
        abort();

    struct chart_sink *sink = &charts[is_service][index];
    if (!*chart_ptr) {
        *chart_ptr = &sink->chart;
        sink->definitions++;
    }
    sink->updates++;
    sink->value = value;
}

void rrdset_is_obsolete___safe_from_collector_thread(RRDSET *chart)
{
    struct chart_sink *sink = (struct chart_sink *)chart;
    sink->obsoletions++;
}

static void fd_collect(bool ready, bool errors)
{
    if (published_row)
        service_row.fd = published_row->fd;
    cgroup_ebpfgo_fd_set_snapshot_ready(ready, errors);
    if (ready)
        cgroup_ebpfgo_fd_update_locked();
    cgroup_ebpfgo_fd_update_charts(&container);
    cgroup_ebpfgo_fd_update_charts(&service);
}

#define CHECK(condition) do { if (!(condition)) { \
    fprintf(stderr, "%s:%d: %s\n", __func__, __LINE__, #condition); return 1; \
} } while (0)

static int test_error_chart_lifecycle(void)
{
    pid_t pid = fd_row.pid;
    pid_t service_pid = service_row.pid;
    container = (struct cgroup) {.enabled = true, .ebpf_pids = &pid, .ebpf_pids_count = 1, .next = &service};
    service = (struct cgroup) {.enabled = true, .options = CGROUP_OPTIONS_SYSTEM_SLICE_SERVICE,
                               .ebpf_pids = &service_pid, .ebpf_pids_count = 1};
    fd_row.fd = (struct ebpf_publish_fd_stat) {
        .ct = 1, .fd_update_every_s = 5, .open_call = 20, .close_call = 15, .open_err = 10, .close_err = 5,
    };
    published_row = &fd_row;

    fd_collect(true, false);
    CHECK(container.st_fd_open && service.st_fd_close && !container.st_fd_open_error && !service.st_fd_close_error);
    fd_row.fd.ct++;
    fd_collect(true, true);
    CHECK(container.st_fd_open_error && service.st_fd_close_error);
    CHECK(charts[0][2].value == 2 * CGROUP_EBPFGO_FD_RATE_SCALE);
    CHECK(charts[1][3].value == CGROUP_EBPFGO_FD_RATE_SCALE);

    fd_collect(false, false);
    CHECK(container.st_fd_open_error && service.st_fd_close_error);
    CHECK(charts[0][2].updates == 1 && charts[1][3].updates == 1);

    // Retirement must reach temporarily ineligible targets as well.
    service.pending_renames = 1;
    fd_collect(true, false);
    CHECK(!container.st_fd_open_error && !container.st_fd_close_error);
    CHECK(!service.st_fd_open_error && !service.st_fd_close_error);
    for (size_t i = 0; i < _countof(charts); i++) {
        CHECK(charts[i][2].obsoletions == 1 && charts[i][3].obsoletions == 1);
        CHECK(charts[i][2].updates == 1 && charts[i][3].updates == 1);
    }
    CHECK(charts[0][0].value == 4 * CGROUP_EBPFGO_FD_RATE_SCALE);
    CHECK(charts[0][0].updates == 3 && charts[0][0].obsoletions == 0);

    service.pending_renames = 0;
    fd_collect(true, true);
    for (size_t i = 0; i < _countof(charts); i++) {
        CHECK(charts[i][0].definitions == 1 && charts[i][1].definitions == 1);
        CHECK(charts[i][2].definitions == 2 && charts[i][3].definitions == 2);
        CHECK(charts[i][2].value == 0 && charts[i][3].value == 0);
    }

    // Consume a hidden row with the legacy producer's error fields populated.
    fd_row.fd.ct++;
    fd_collect(true, false);
    fd_collect(true, true);
    CHECK(charts[0][2].value == 0 && charts[1][3].value == 0);
    fd_row.fd.ct++;
    fd_collect(true, true);
    CHECK(charts[0][2].value == 2 * CGROUP_EBPFGO_FD_RATE_SCALE);
    CHECK(charts[1][3].value == CGROUP_EBPFGO_FD_RATE_SCALE);

    // NULL and an FD row with ct==0 both signal missing data. Holding PID
    // membership past the token grace avoids replaying its old published row.
    const struct ebpf_pid_stat other_module_row = {.pid = fd_row.pid};
    published_row = &other_module_row;
    fd_collect(true, true);
    CHECK(charts[0][0].value == 0 && charts[1][3].value == 0);
    published_row = NULL;
    for (size_t i = 0; i < fd_row.fd.fd_update_every_s + 1; i++)
        fd_collect(true, true);
    published_row = &fd_row;
    fd_collect(true, true);
    CHECK(charts[0][0].value == 0 && charts[1][3].value == 0);
    return 0;
}

static int expect_fd_sample(size_t group, int poll, unsigned opens, unsigned closes, unsigned open_err, unsigned close_err)
{
    const unsigned rates[] = {opens, closes, open_err, close_err};
    for (size_t i = 0; i < _countof(rates); i++) {
        collected_number want = (collected_number)(rates[i] * CGROUP_EBPFGO_FD_RATE_SCALE);
        if (charts[group][i].value != want) {
            fprintf(stderr, "%s poll %d %s: got %lld, want %lld\n", group ? "destination" : "source",
                    poll, chart_ids[i], (long long)charts[group][i].value, (long long)want);
            return 1;
        }
    }
    return 0;
}

static int test_rate_window_across_move(void)
{
    pid_t pid = fd_row.pid;
    container = (struct cgroup){.enabled = true, .ebpf_pids = &pid, .next = &service};
    service = (struct cgroup){.enabled = true, .options = CGROUP_OPTIONS_SYSTEM_SLICE_SERVICE, .ebpf_pids = &pid};
    fd_row.fd = (struct ebpf_publish_fd_stat){
        .ct = fd_row.fd.ct + 1, .fd_update_every_s = 6, .open_call = 600, .close_call = 600,
        .open_err = 12, .close_err = 6,
    };
    published_row = &fd_row;

    int failed = 0;
    for (int poll = 1; poll <= 11; poll++) {
        container.ebpf_pids_count = poll <= 5;
        service.ebpf_pids_count = poll > 5;
        fd_collect(true, true);
        bool source = poll <= 5;
        bool destination = poll == 6;
        failed |= expect_fd_sample(0, poll, source * 100, source * 100, source * 2, source);
        failed |= expect_fd_sample(1, poll, destination * 100, destination * 100, destination * 2, destination);
    }

    // The old timestamp stays published while the PID is outside monitored groups.
    service.ebpf_pids_count = 0;
    for (int poll = 12; poll <= 20; poll++)
        fd_collect(true, true);
    service.ebpf_pids_count = 1;
    fd_collect(true, true);
    failed |= expect_fd_sample(1, 21, 0, 0, 0, 0);

    // A fresh interval starts in the destination. A move during the next
    // membership scan can put the PID in both lists for one poll.
    fd_row.fd.ct++;
    fd_row.fd.fd_update_every_s = 2;
    fd_collect(true, true);
    failed |= expect_fd_sample(1, 22, 300, 300, 6, 3);
    container.ebpf_pids_count = 1;
    fd_collect(true, true);
    failed |= expect_fd_sample(0, 23, 300, 300, 6, 3);
    failed |= expect_fd_sample(1, 23, 0, 0, 0, 0);
    fd_collect(true, true);
    failed |= expect_fd_sample(0, 24, 0, 0, 0, 0);
    failed |= expect_fd_sample(1, 24, 0, 0, 0, 0);
    return failed;
}

static int expect_rate(const char *name, long long actual, long long expected)
{
    if (actual == expected)
        return 0;

    fprintf(stderr, "%s: got %lld, want %lld\n", name, actual, expected);
    return 1;
}

int main(void)
{
    long long open = 0;
    long long close = 0;

    /* PID one reports 10 calls in one second; PID two reports 100 in ten. */
    open = cgroup_ebpfgo_fd_add_rate(open, cgroup_ebpfgo_fd_normalize_rate(10, 1));
    open = cgroup_ebpfgo_fd_add_rate(open, cgroup_ebpfgo_fd_normalize_rate(100, 10));
    close = cgroup_ebpfgo_fd_add_rate(close, cgroup_ebpfgo_fd_normalize_rate(10, 1));
    close = cgroup_ebpfgo_fd_add_rate(close, cgroup_ebpfgo_fd_normalize_rate(100, 10));

    int failed = 0;
    failed |= expect_rate("mixed-cadence open", open, 20 * CGROUP_EBPFGO_FD_RATE_SCALE);
    failed |= expect_rate("mixed-cadence close", close, 20 * CGROUP_EBPFGO_FD_RATE_SCALE);

    /* A ten-second FD row remains consumed across three one-second cgroup.procs
     * gaps, then expires after a complete producer interval. */
    failed |= expect_rate("fd token grace", cgroup_ebpfgo_fd_token_grace_generations(10, 1), 10);
    failed |= expect_rate("fd token survives short gap", cgroup_ebpfgo_fd_token_expired(1, 4, 10, 1), 0);
    failed |= expect_rate("fd token survives producer interval boundary", cgroup_ebpfgo_fd_token_expired(1, 11, 10, 1), 0);
    failed |= expect_rate("fd token expires after producer interval", cgroup_ebpfgo_fd_token_expired(1, 12, 10, 1), 1);
    failed |= test_error_chart_lifecycle();
    failed |= test_rate_window_across_move();
    freez(cgroup_ebpfgo_fd_pid_tokens);
    return failed;
}
