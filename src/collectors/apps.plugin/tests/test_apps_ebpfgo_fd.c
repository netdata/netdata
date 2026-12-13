// SPDX-License-Identifier: GPL-3.0-or-later

#include "../apps_ebpf_shared_memory.c"

static FILE *chart_output;
#undef stdout
#define stdout chart_output
#include "../apps_output.c"
#undef stdout

int update_every = 1;
int enable_file_charts;
int pss_refresh_period;
bool enable_detailed_uptime_charts;
bool enable_guest_charts;
bool enable_users_charts;
bool enable_groups_charts;
bool include_exited_childs;
NETDATA_DOUBLE utime_fix_ratio, stime_fix_ratio, gtime_fix_ratio;
NETDATA_DOUBLE minflt_fix_ratio, majflt_fix_ratio, cutime_fix_ratio, cstime_fix_ratio, cgtime_fix_ratio;
NETDATA_DOUBLE cminflt_fix_ratio, cmajflt_fix_ratio;
struct target *apps_groups_root_target;

static struct pid_stat process = {.pid = 42, .updated = true};
static const struct ebpf_pid_stat *pid_row;
static bool snapshot_ready;
static uint32_t snapshot_flags;

struct pid_stat *root_of_pids(void)
{
    return &process;
}

bool netdata_ebpfgo_shared_pid_memory_refresh(
    netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused,
    const char *shm_name __maybe_unused,
    const char *sem_name __maybe_unused)
{
    return snapshot_ready;
}

uint32_t netdata_ebpfgo_shared_pid_memory_flags(const netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused)
{
    return snapshot_flags;
}

const struct ebpf_pid_stat *netdata_ebpfgo_shared_pid_memory_lookup(
    const netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused, pid_t pid)
{
    return snapshot_ready && pid == process.pid ? pid_row : NULL;
}

static char *collect(struct target_family *family, bool ready, uint32_t flags, const struct ebpf_pid_stat *row)
{
    snapshot_ready = ready;
    snapshot_flags = flags;
    pid_row = row;
    apps_ebpf_shared_memory_refresh();
    apps_ebpf_sync_pid_stat(&process);
    if (apps_ebpf_fd_data_ready())
        apps_ebpf_accumulate_fd();

    char *output = NULL;
    size_t output_size = 0;
    chart_output = open_memstream(&output, &output_size);
    if (!chart_output)
        abort();
    send_charts_updates_to_netdata(family);
    send_collected_data_to_netdata(family, USEC_PER_SEC);
    if (fclose(chart_output) != 0)
        abort();
    return output;
}

#define CHECK(condition) do { if (!(condition)) { \
    fprintf(stderr, "%s:%d: %s\n", __func__, __LINE__, #condition); return 1; \
} } while (0)

int main(void)
{
    enum { fd = EBPFGO_SHM_FLAG_FD, fd_errors = EBPFGO_SHM_FLAG_FD | EBPFGO_SHM_FLAG_FD_ERRORS };
    struct target app = {.name = string_strdupz("workload"), .clean_name = string_strdupz("workload")};
    app.values[PDF_PROCESSES] = 1;
    process.target = apps_groups_root_target = &app;
    struct target_family family = {
        .type = NETDATA_APP_FAMILY, .lbl_name = "app", .title = "App", .root = &apps_groups_root_target,
    };
    struct ebpf_pid_stat row = {.fd = {.ct = 1, .open_call = 20, .open_err = 3, .close_call = 10, .close_err = 2}};
    const struct ebpf_pid_stat other_module_row = {0};
    const char *open_chart = "CHART app.workload_ebpf_file_open ";
    const char *open_sample = "BEGIN app.workload_ebpf_file_open ";
    const char *error_chart = "CHART app.workload_ebpf_file_open_error ";
    const char *error_sample = "BEGIN app.workload_ebpf_file_open_error ";

    char *output = collect(&family, true, fd, &row);
    CHECK(strstr(output, open_chart) && strstr(output, open_sample) && !strstr(output, "_error"));
    CHECK(app.fd_totals.open_call == 20 && app.fd_totals.open_err == 0);
    free(output);

    row.fd.ct++;
    output = collect(&family, true, fd_errors, &row);
    CHECK(!strstr(output, open_chart) && strstr(output, open_sample));
    CHECK(strstr(output, error_chart) && strstr(output, error_sample));
    CHECK(!strstr(output, " obsolete") && app.fd_totals.open_err == 3 && app.fd_totals.close_err == 2);
    free(output);

    output = collect(&family, false, fd, NULL);
    CHECK(!strstr(output, "ebpf_file_") && (app.charts & TARGET_CHARTS_EBPF_FD_ERRORS));
    free(output);
    output = collect(&family, true, EBPFGO_SHM_FLAG_DCSTAT, &other_module_row);
    CHECK(!strstr(output, "ebpf_file_") && (app.charts & TARGET_CHARTS_EBPF_FD_ERRORS));
    free(output);

    struct target late = {.name = string_strdupz("late"), .clean_name = string_strdupz("late")};
    late.values[PDF_PROCESSES] = 1;
    app.next = &late;
    output = collect(&family, true, 0, NULL);
    CHECK(late.exposed && !strstr(output, "late_ebpf_file_open_error"));
    CHECK(app.charts & TARGET_CHARTS_EBPF_FD_ERRORS);
    free(output);

    output = collect(&family, true, fd_errors, &row);
    CHECK(!strstr(output, error_chart) && strstr(output, error_sample));
    CHECK(app.fd_totals.open_call == 40 && app.fd_totals.open_err == 3);
    CHECK(strstr(output, "CHART app.late_ebpf_file_open_error "));
    free(output);

    row.fd.ct++;
    output = collect(&family, true, fd, &row);
    CHECK(strstr(output, open_sample) && !strstr(output, open_chart) && !strstr(output, error_sample));
    CHECK(strstr(output, "app.ebpf_file_open_error stacked 20221 1 obsolete\n"));
    CHECK(strstr(output, "app.ebpf_file_close_error stacked 20223 1 obsolete\n"));
    CHECK(app.fd_totals.open_call == 60 && app.fd_totals.open_err == 3);
    free(output);

    output = collect(&family, true, fd, &other_module_row);
    CHECK(strstr(output, open_sample) && !strstr(output, "_error"));
    free(output);
    output = collect(&family, true, fd_errors, &row);
    CHECK(strstr(output, error_chart) && strstr(output, error_sample) && !strstr(output, " obsolete"));
    CHECK(app.fd_totals.open_call == 60 && app.fd_totals.open_err == 3 && app.fd_totals.close_err == 2);
    free(output);

    row.fd.ct++;
    output = collect(&family, true, fd_errors, &row);
    CHECK(!strstr(output, error_chart) && strstr(output, error_sample));
    CHECK(app.fd_totals.open_call == 80 && app.fd_totals.open_err == 6 && app.fd_totals.close_err == 4);
    free(output);

    size_t output_size = 0;
    output = NULL;
    chart_output = open_memstream(&output, &output_size);
    CHECK(chart_output);
    send_target_charts_obsolete(&late, &family);
    CHECK(fclose(chart_output) == 0);
    CHECK(!late.exposed && !late.charts && (app.charts & TARGET_CHARTS_EBPF_FD_ERRORS));
    CHECK(strstr(output, "app.ebpf_file_open_error stacked 20221 1 obsolete\n"));
    CHECK(strstr(output, "app.ebpf_file_open stacked 20220 1 obsolete\n"));
    free(output);

    string_freez(late.name);
    string_freez(late.clean_name);
    string_freez(app.name);
    string_freez(app.clean_name);
    return 0;
}
