// SPDX-License-Identifier: GPL-3.0-or-later

#define NETDATA_APPS_JVM
#include "../apps_os_linux.c"
#include <sys/prctl.h>
#include <sys/wait.h>

bool debug_enabled = false;
bool apps_jvm_enabled = false;
size_t pagesize = 4096;
bool enable_guest_charts = false;
bool show_guest_time = false;
proc_state proc_state_count[PROC_STATUS_END];

static FILE *cmdline_stat;
static const char *replacement_stat;

void update_pid_comm(struct pid_stat *p, const char *comm) {
    string_freez(p->comm_orig);
    p->comm_orig = string_strdupz(comm);
    if(cmdline_stat) {
        if(replacement_stat) {
            rewind(cmdline_stat);
            fatal_assert(fputs(replacement_stat, cmdline_stat) >= 0 && fflush(cmdline_stat) == 0);
        }
        char buf[256];
        fatal_assert(apps_os_get_pid_cmdline_linux(p, buf, sizeof(buf)));
    }
}

#if defined(ENABLE_PLUGIN_EBPF_DEV)
uint64_t apps_process_scope_generation;
static unsigned scope_identity_resets;
static bool scope_cmdline_ok = true;
static pid_t scope_exit_after_comm;

uint64_t apps_process_scope_monotonic_ns(void) {
    struct timespec ts;
    if(clock_gettime(CLOCK_MONOTONIC, &ts) != 0)
        return 0;
    return (uint64_t)ts.tv_sec * NSEC_PER_SEC + (uint64_t)ts.tv_nsec;
}

void apps_reset_pid_identity(struct pid_stat *p __maybe_unused) {
    scope_identity_resets++;
}

static void exit_scope_child(void) {
    pid_t pid = scope_exit_after_comm;
    scope_exit_after_comm = 0;
    fatal_assert(kill(pid, SIGKILL) == 0);
    fatal_assert(waitpid(pid, NULL, 0) == pid);
}

bool apps_update_scoped_pid_comm(struct pid_stat *p, const char *comm) {
    update_pid_comm(p, comm);
    if(scope_exit_after_comm == p->pid)
        exit_scope_child();
    return scope_cmdline_ok;
}
#endif

static unsigned cgroup_unlinks;

void apps_cgroups_lookup_unlink_pid(struct pid_stat *p) {
    if(p->cgroup_cache)
        cgroup_unlinks++;
    p->cgroup_cache = NULL;
}

#define CHECK(condition) do { if(!(condition)) { \
    fprintf(stderr, "%s:%d: %s\n", __func__, __LINE__, #condition); return false; \
} } while(0)

static void stat_fixture(char *buf, size_t size, const char *comm, size_t count) {
    size_t len = snprintf(buf, size, "123 (%s) S", comm);
    for(size_t field = 3; field < count; field++)
        len += snprintf(buf + len, size - len, " %zu", field);
    snprintf(buf + len, size - len, "\n");
}

static bool write_stat_birth(FILE *fp, uint64_t birth) {
    char buf[4096];
    size_t len = snprintf(buf, sizeof(buf), "123 (worker) S");
    for(size_t field = 3; field < 22; field++)
        len += snprintf(buf + len, sizeof(buf) - len, " %" PRIu64, field == 21 ? birth : (uint64_t)field);
    snprintf(buf + len, sizeof(buf) - len, "\n");
    rewind(fp);
    return ftruncate(fileno(fp), 0) == 0 && fputs(buf, fp) >= 0 && fflush(fp) == 0;
}

static bool test_new_instance_clears_cgroup(void) {
    FILE *fp = tmpfile();
    CHECK(fp);
    char path[64];
    snprintf(path, sizeof(path), "/proc/self/fd/%d", fileno(fp));
    struct cgroup_lookup_entry *cache = (struct cgroup_lookup_entry *)&cgroup_unlinks;
    struct pid_stat p = {.pid = 123, .stat_filename = path, .stat_collected_usec = 2 * USEC_PER_SEC,
                         .last_stat_collected_usec = USEC_PER_SEC};
    cgroup_unlinks = 0;

    // First sight arms the burst of cgroup reads.
    CHECK(write_stat_birth(fp, 500));
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 500 && !p.cgroup_path && p.cgroup_burst_reads == APPS_PID_CGROUP_BURST_READS);

    // The same process keeps its cached cgroup and does not re-arm the burst.
    p.cgroup_path = string_strdupz("/system.slice/old.service");
    p.cgroup_cache = cache;
    p.cgroup_burst_reads = 0;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.cgroup_path && p.cgroup_cache == cache && !p.cgroup_burst_reads && !cgroup_unlinks);

    // A reused PID (new start time) drops the previous process' cgroup and metadata link before anything else can fail.
    CHECK(write_stat_birth(fp, 900));
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 900 && !p.cgroup_path && !p.cgroup_cache && cgroup_unlinks == 1);
    CHECK(p.cgroup_burst_reads == APPS_PID_CGROUP_BURST_READS);

    string_freez(p.comm_orig);
    CHECK(fclose(fp) == 0);
    return true;
}

static bool test_names(void) {
    const char *names[] = {"normal", "next-server (v", "bad) name", "a(b)c", "(", ")", "", "a\nb\tc", "))(("};
    for(size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
        char buf[4096], *fields[44];
        stat_fixture(buf, sizeof(buf), names[i], 44);
        CHECK(parse_proc_pid_stat(buf, fields, 44));
        CHECK(strcmp(fields[0], "123") == 0);
        CHECK(strcmp(fields[1], names[i]) == 0);
        CHECK(strcmp(fields[2], "S") == 0);
        for(size_t f = 3; f < 44; f++)
            CHECK(str2uint64_t(fields[f], NULL) == f);
    }
    return true;
}

static bool test_invalid_records(void) {
    const char *invalid[] = {"", "123 no delimiters\n", "123 (name S 1\n", "123 name) S 1\n",
                             "123 (name) SS 1\n", "123 (name) S 1\n"};
    for(size_t i = 0; i < sizeof(invalid) / sizeof(invalid[0]); i++) {
        char buf[4096], *fields[44];
        snprintf(buf, sizeof(buf), "%s", invalid[i]);
        CHECK(!parse_proc_pid_stat(buf, fields, 22));
    }
    char buf[4096], *fields[44];
    stat_fixture(buf, sizeof(buf), "name", 22);
    CHECK(!parse_proc_pid_stat(buf, fields, 44));
    stat_fixture(buf, sizeof(buf), "name", 44);
    buf[strlen(buf) - 1] = '\0';
    CHECK(!parse_proc_pid_stat(buf, fields, 44));
    stat_fixture(buf, sizeof(buf), "name", 44);
    char *number = strstr(buf, " 13 ");
    CHECK(number);
    number[1] = 'x';
    CHECK(!parse_proc_pid_stat(buf, fields, 44));
    return true;
}

static bool test_reader(void) {
    FILE *fp = tmpfile();
    CHECK(fp);
    char path[64];
    snprintf(path, sizeof(path), "/proc/self/fd/%d", fileno(fp));
    struct pid_stat p = {.pid = 123, .stat_filename = path, .stat_collected_usec = 2 * USEC_PER_SEC,
                         .last_stat_collected_usec = USEC_PER_SEC};
    char buf[4096];
    stat_fixture(buf, sizeof(buf), "next-server (v", 44);
    CHECK(fputs(buf, fp) >= 0 && fflush(fp) == 0);
    enable_guest_charts = true;
    int saved_open_flags = procfile_open_flags;
    procfile_open_flags = O_RDONLY | O_NOFOLLOW;
    CHECK(!apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(!p.comm_orig && !p.starttime);
    procfile_open_flags = saved_open_flags;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.ppid == 3 && p.state == 'S' && p.starttime == 21 && p.values[PDF_THREADS] == 19);
    CHECK(strcmp(string2str(p.comm_orig), "next-server (v") == 0);
    const PID_FIELD counters[] = {PDF_MINFLT, PDF_CMINFLT, PDF_MAJFLT, PDF_CMAJFLT,
                                 PDF_UTIME, PDF_STIME, PDF_CUTIME, PDF_CSTIME, PDF_GTIME, PDF_CGTIME};
    const uint64_t expected[] = {9, 10, 11, 12, 13, 14, 15, 16, 42, 43};
    for(size_t i = 0; i < sizeof(counters) / sizeof(counters[0]); i++)
        CHECK(p.raw[counters[i]] == expected[i]);

    struct pid_stat before = p;
    rewind(fp);
    CHECK(ftruncate(fileno(fp), 0) == 0);
    CHECK(fputs("123 (broken) S 1\n", fp) >= 0 && fflush(fp) == 0);
    CHECK(!apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(memcmp(&p, &before, sizeof(p)) == 0);
    string_freez(p.comm_orig);
    CHECK(fclose(fp) == 0);
    enable_guest_charts = false;
    return true;
}

static bool test_jvm_command(void) {
    FILE *fp = tmpfile();
    CHECK(fp);
    char path[64], buf[256];
    snprintf(path, sizeof(path), "/proc/self/fd/%d", fileno(fp));
    struct pid_stat p = {.comm_orig = string_strdupz("java"), .cmdline_filename = path};

    // These two invocations have identical flattened process text.
    const char spaced[] = "java\0-jar\0orders.jar backup.jar";
    const char separate[] = "java\0-jar\0orders.jar\0backup.jar";
    apps_jvm_enabled = true;
    CHECK(fwrite(spaced, 1, sizeof(spaced), fp) == sizeof(spaced) && fflush(fp) == 0);
    CHECK(apps_os_get_pid_cmdline_linux(&p, buf, sizeof(buf)));
    CHECK(!p.jvm_name && !strcmp(buf, "java -jar orders.jar backup.jar"));

    rewind(fp);
    CHECK(fwrite(separate, 1, sizeof(separate), fp) == sizeof(separate) && fflush(fp) == 0);
    apps_jvm_enabled = false;
    CHECK(apps_os_get_pid_cmdline_linux(&p, buf, sizeof(buf)) && !p.jvm_name);
    apps_jvm_enabled = true;
    CHECK(apps_os_get_pid_cmdline_linux(&p, buf, sizeof("java\0-jar\0orders.jar") + 1) && !p.jvm_name);
    CHECK(apps_os_get_pid_cmdline_linux(&p, buf, sizeof(buf)));
    CHECK(!strcmp(buf, "java -jar orders.jar backup.jar"));
    CHECK(p.jvm_name_pending && !strcmp(string2str(p.jvm_name), "orders"));

    // A preloaded process can disappear before enumeration confirms its pending name.
    rewind(fp);
    stat_fixture(buf, sizeof(buf), "java", 44);
    CHECK(fputs(buf, fp) >= 0 && fflush(fp) == 0);
    p.stat_filename = path;
    p.pid = 123;
    p.starttime = 10;
    p.stat_collected_usec = 2 * USEC_PER_SEC;
    p.last_stat_collected_usec = USEC_PER_SEC;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 21 && !p.jvm_name && !p.jvm_name_pending);

    // Reuse the PID between stat and the synchronous command read.
    FILE *command = tmpfile();
    CHECK(command && fwrite(separate, 1, sizeof(separate), command) == sizeof(separate) && fflush(command) == 0);
    char cmd_path[64];
    snprintf(cmd_path, sizeof(cmd_path), "/proc/self/fd/%d", fileno(command));
    p.cmdline_filename = cmd_path;
    char *birth = strstr(buf, " 21 22 ");
    CHECK(birth);
    birth[2] = '2';
    cmdline_stat = fp;
    replacement_stat = buf;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 21 && !p.jvm_name && !p.jvm_name_pending);
    replacement_stat = NULL;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 22 && p.jvm_name_pending && !strcmp(string2str(p.jvm_name), "orders"));
    cmdline_stat = NULL;
    CHECK(fclose(command) == 0);

    apps_jvm_enabled = false;
    string_freez(p.comm_orig);
    string_freez(p.jvm_name);
    fclose(fp);
    return true;
}

static bool test_jvm_rss(void) {
    FILE *fp = tmpfile();
    CHECK(fp);
    char path[64], buf[4096];
    snprintf(path, sizeof(path), "/proc/self/fd/%d", fileno(fp));
    struct pid_stat p = {.pid = 123, .stat_filename = path, .stat_collected_usec = 2 * USEC_PER_SEC,
                         .last_stat_collected_usec = USEC_PER_SEC};
    apps_jvm_enabled = true;
    stat_fixture(buf, sizeof(buf), "java", 44);
    CHECK(fputs(buf, fp) >= 0 && fflush(fp) == 0);
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.starttime == 21 && p.jvm_rss_collected && p.jvm_rss_bytes == 23 * pagesize);
    enable_guest_charts = true;
    pagesize = 65536;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.jvm_rss_collected && p.jvm_rss_bytes == 23 * pagesize);
    enable_guest_charts = false;
    pagesize = 4096;

    // Missing or malformed optional RSS must not keep an old value or invalidate the process.
    const char *suffixes[] = {" 22 0\n", "\n", " 22 -1\n", " 22 24x\n", " 22 18446744073709551615\n"};
    for(size_t i = 0; i < sizeof(suffixes) / sizeof(suffixes[0]); i++) {
        rewind(fp);
        CHECK(ftruncate(fileno(fp), 0) == 0);
        stat_fixture(buf, sizeof(buf), "java", 22);
        buf[strlen(buf) - 1] = '\0';
        CHECK(fprintf(fp, "%s%s", buf, suffixes[i]) > 0 && fflush(fp) == 0);
        CHECK(apps_os_read_pid_stat_linux(&p, NULL));
        CHECK(p.starttime == 21 && p.jvm_rss_collected == (i == 0));
        if(i == 0)
            CHECK(p.jvm_rss_bytes == 0);
    }
    string_freez(p.comm_orig);
    CHECK(fclose(fp) == 0);
    apps_jvm_enabled = false;
    return true;
}

static bool test_live_kernel_names(void) {
    char original[16];
    CHECK(prctl(PR_GET_NAME, original) == 0);
    const char *names[] = {"normal", "next-server (v", "bad) name", "a\nb\tc", ""};
    struct pid_stat p = {.pid = getpid(), .stat_filename = "/proc/self/stat",
                         .stat_collected_usec = 2 * USEC_PER_SEC, .last_stat_collected_usec = USEC_PER_SEC};
    for(size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
        CHECK(prctl(PR_SET_NAME, names[i]) == 0);
        CHECK(apps_os_read_pid_stat_linux(&p, NULL));
        CHECK(p.ppid == getppid());
        CHECK(strcmp(string2str(p.comm_orig), names[i]) == 0);
        CHECK(p.values[PDF_THREADS] >= 1 && p.starttime > 0);
    }
    CHECK(prctl(PR_SET_NAME, original) == 0);
    string_freez(p.comm_orig);
    return true;
}

#if defined(ENABLE_PLUGIN_EBPF_DEV)
static bool test_live_scope_identity(void) {
    netdata_configured_host_prefix = "";
    apps_process_scope_generation = 1;
    struct pid_stat p = {.pid = getpid(), .stat_filename = "/proc/self/stat",
                         .stat_collected_usec = 2 * USEC_PER_SEC, .last_stat_collected_usec = USEC_PER_SEC};
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.scope_generation == 1 && p.scope_from && p.scope_to >= p.scope_from);
    CHECK(p.scope_proc_inode && scope_identity_resets == 1);

    p.scope_birth_tick_elapsed = true;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(scope_identity_resets == 1);

    p.scope_birth_tick_elapsed = false;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(scope_identity_resets == 2);

    p.scope_birth_tick_elapsed = true;
    p.scope_proc_inode++;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(scope_identity_resets == 3);

    apps_process_scope_generation = 2;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.scope_generation == 2 && scope_identity_resets == 4);

    p.scope_birth_tick_elapsed = true;
    scope_cmdline_ok = false;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.scope_from && !p.scope_to);
    scope_cmdline_ok = true;

    pid_t child = fork();
    CHECK(child != -1);
    if(!child) {
        for(;;)
            pause();
    }
    scope_exit_after_comm = child;
    struct pid_stat exiting = {.pid = child, .stat_collected_usec = 2 * USEC_PER_SEC,
                               .last_stat_collected_usec = USEC_PER_SEC};
    bool collected = apps_os_read_pid_stat_linux(&exiting, NULL);
    bool interrupted = scope_exit_after_comm == 0;
    if(!interrupted)
        exit_scope_child();
    bool omitted = exiting.scope_from && !exiting.scope_to;
    freez(exiting.stat_filename);
    string_freez(exiting.comm_orig);
    CHECK(collected && interrupted && omitted);

    apps_process_scope_generation = 0;
    CHECK(apps_os_read_pid_stat_linux(&p, NULL));
    CHECK(p.scope_generation == 0 && scope_identity_resets == 5);

    p.cmdline_filename = "/proc/self/this-is-not-cmdline";
    char cmdline[128];
    CHECK(!apps_os_get_pid_cmdline_linux(&p, cmdline, sizeof(cmdline)));
    scoped_cmdline_dir = open("/proc/self", O_PATH | O_DIRECTORY | O_CLOEXEC);
    CHECK(scoped_cmdline_dir != -1);
    bool read = apps_os_get_pid_cmdline_linux(&p, cmdline, sizeof(cmdline));
    close(scoped_cmdline_dir);
    scoped_cmdline_dir = -1;
    CHECK(read);

    string_freez(p.comm_orig);
    return true;
}
#endif

int main(void) {
    if(!test_names() || !test_invalid_records() || !test_reader() || !test_jvm_command() ||
       !test_jvm_rss() || !test_live_kernel_names() || !test_new_instance_clears_cgroup())
        return 1;
#if defined(ENABLE_PLUGIN_EBPF_DEV)
    if(!test_live_scope_identity())
        return 1;
#endif
    puts("apps stat tests passed");
    return 0;
}
