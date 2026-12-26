// SPDX-License-Identifier: GPL-3.0-or-later

#define NETDATA_APPS_JVM
#include "../apps_pid.c"
#include "../apps_pid_match.c"
#include "../apps_targets.c"
#include "../apps_aggregations.c"
#include "../apps_incremental_collection.c"

#define main apps_plugin_main
#include "../apps_plugin.c"
#undef main

bool apps_jvm_enabled = false;
void apps_jvm_scan_pid(struct pid_stat *p __maybe_unused) {
    // JVM discovery is outside these tests: only the cgroup refresh policy depends on apps_jvm_enabled.
}

static const char *os_cmdline;
static size_t cmdline_reads;

bool apps_os_get_pid_cmdline_linux(struct pid_stat *p __maybe_unused, char *buf, size_t size) {
    cmdline_reads++;
    if(!os_cmdline) {
        errno = ENOENT;
        return false;
    }
    snprintf(buf, size, "%s", os_cmdline);
    return true;
}

static const char *os_cgroup;
static size_t cgroup_reads;

bool apps_os_read_pid_cgroup_linux(struct pid_stat *p, void *ptr __maybe_unused) {
    cgroup_reads++;
    string_freez(p->cgroup_path);
    p->cgroup_path = os_cgroup ? string_strdupz(os_cgroup) : NULL;
    if(!os_cgroup) errno = ENOENT;
    return os_cgroup != NULL;
}

// Collection-level stubs: the cgroup refresh runs after successful stat and status reads.
static bool os_stat_ok = true, os_status_ok = true;
bool apps_ebpf_sync_pid_stat(struct pid_stat *p __maybe_unused) { return false; }
bool apps_os_read_pid_stat_linux(struct pid_stat *p __maybe_unused, void *ptr __maybe_unused) {
    if(!os_stat_ok) errno = ENOENT;
    return os_stat_ok;
}
bool apps_os_read_pid_io_linux(struct pid_stat *p __maybe_unused, void *ptr __maybe_unused) { return true; }
bool apps_os_read_pid_status_linux(struct pid_stat *p __maybe_unused, void *ptr __maybe_unused) {
    if(!os_status_ok) errno = ENOENT;
    return os_status_ok;
}
bool apps_os_read_pid_limits_linux(struct pid_stat *p __maybe_unused, void *ptr __maybe_unused) { return true; }
int read_pid_file_descriptors(struct pid_stat *p __maybe_unused, void *ptr __maybe_unused) { return 1; }

#define CHECK(condition) do { if(!(condition)) { \
    fprintf(stderr, "%s:%d: %s\n", __func__, __LINE__, #condition); return false; \
} } while(0)

static void clear_identity(struct pid_stat *p) {
    string_freez(p->comm_orig);
    string_freez(p->comm);
    string_freez(p->cmdline);
}

static bool test_refresh_schedule(void) {
    struct pid_stat p = {.pid = 60};
    struct target assigned = {0};
    global_iterations_counter = 1;
    cmdline_reads = 0;
    os_cmdline = "/bin/launcher";
    update_pid_comm(&p, "launcher");
    CHECK(cmdline_reads == 1);
    p.target = &assigned;

    global_iterations_counter = 2;
    os_cmdline = "/bin/clickhouse-server --new";
    update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 2);
    CHECK(strcmp(string2str(p.cmdline), os_cmdline) == 0);
    CHECK(strcmp(string2str(p.comm), "clickhouse-server") == 0);
    CHECK(!p.target && p.identity_changed && !p.matched_by_config);

    p.target = &assigned;
    p.identity_changed = false;
    p.matched_by_config = true;
    for(global_iterations_counter = 3; global_iterations_counter <= 60; global_iterations_counter++)
        update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 4);
    CHECK(p.target == &assigned && !p.identity_changed && p.matched_by_config);

    os_cmdline = "/bin/other --new";
    global_iterations_counter = 90;
    update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 5 && !p.target);
    CHECK(strcmp(string2str(p.comm), "clickhouse-serv") == 0);
    CHECK(!p.matched_by_config);

    // A failed refresh keeps the cached cmdline and matching; the next scheduled iteration retries.
    os_cmdline = NULL;
    p.target = &assigned;
    p.identity_changed = false;
    p.matched_by_config = true;
    global_iterations_counter = 120;
    update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 6);
    CHECK(strcmp(string2str(p.cmdline), "/bin/other --new") == 0);
    CHECK(strcmp(string2str(p.comm), "clickhouse-serv") == 0);
    CHECK(p.target == &assigned && !p.identity_changed && p.matched_by_config);
    os_cmdline = "/bin/clickhouse-server --recovered";
    for(global_iterations_counter = 121; global_iterations_counter <= 150; global_iterations_counter++)
        update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 7);
    CHECK(strcmp(string2str(p.cmdline), os_cmdline) == 0);
    clear_identity(&p);
    return true;
}

static bool test_staggering_and_initial_failure(void) {
    struct pid_stat processes[30] = {0};
    global_iterations_counter = 1;
    os_cmdline = NULL;
    cmdline_reads = 0;
    for(size_t i = 0; i < 30; i++) {
        processes[i].pid = 300 + i;
        update_pid_comm(&processes[i], "worker");
        CHECK(!processes[i].cmdline);
    }
    CHECK(cmdline_reads == 30);
    os_cmdline = "/bin/worker";
    for(global_iterations_counter = 2; global_iterations_counter <= 31; global_iterations_counter++) {
        cmdline_reads = 0;
        for(size_t i = 0; i < 30; i++)
            update_pid_comm(&processes[i], "worker");
        CHECK(cmdline_reads == 1);
    }
    for(size_t i = 0; i < 30; i++) {
        CHECK(strcmp(string2str(processes[i].cmdline), os_cmdline) == 0);
        clear_identity(&processes[i]);
    }
    return true;
}

static bool test_failed_read_after_name_change(void) {
    struct pid_stat p = {.pid = 61};
    struct target assigned = {0};
    global_iterations_counter = 1;
    cmdline_reads = 0;
    os_cmdline = "/bin/clickhouse-server --old";
    update_pid_comm(&p, "clickhouse-serv");
    CHECK(strcmp(string2str(p.comm), "clickhouse-server") == 0);
    p.target = &assigned;
    p.identity_changed = false;

    // The process name changed (exec) and the new cmdline cannot be read: the cached one belonged to the old program.
    os_cmdline = NULL;
    global_iterations_counter = 2;
    update_pid_comm(&p, "worker");
    CHECK(cmdline_reads == 2);
    CHECK(!p.cmdline && !p.target && p.identity_changed && !p.matched_by_config);
    CHECK(strcmp(string2str(p.comm), "worker") == 0);
    clear_identity(&p);
    return true;
}

static bool test_empty_read_clears_cmdline(void) {
    struct pid_stat p = {.pid = 62};
    struct target assigned = {0};
    global_iterations_counter = 1;
    os_cmdline = "/bin/clickhouse-server --old";
    update_pid_comm(&p, "clickhouse-serv");
    p.target = &assigned;
    p.identity_changed = false;

    // A successful empty read (zombie) clears the cmdline even though the process name did not change.
    os_cmdline = "";
    cmdline_reads = 0;
    global_iterations_counter = 32;
    update_pid_comm(&p, "clickhouse-serv");
    CHECK(cmdline_reads == 1);
    CHECK(!p.cmdline && !p.target && p.identity_changed);
    CHECK(strcmp(string2str(p.comm), "clickhouse-serv") == 0);
    clear_identity(&p);
    return true;
}

static bool test_empty_identity(void) {
    struct pid_stat p = {.pid = 60};
    struct target assigned = {0};
    os_cmdline = "";
    cmdline_reads = 0;
    global_iterations_counter = 1;
    update_pid_comm(&p, "");
    p.target = &assigned;
    p.identity_changed = false;
    for(global_iterations_counter = 2; global_iterations_counter <= 31; global_iterations_counter++)
        update_pid_comm(&p, "");
    CHECK(cmdline_reads == 2);
    CHECK(p.target == &assigned && !p.identity_changed);
    clear_identity(&p);
    return true;
}

static bool test_literal_parentheses(void) {
    const char *names[] = {"(worker)", "((worker))", "()"};
    const char *cmdlines[] = {NULL, "", "/usr/bin/(worker)"};
    APPS_MATCH bare_worker = pid_match_create("worker");
    for(size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
        for(size_t j = 0; j < sizeof(cmdlines) / sizeof(cmdlines[0]); j++) {
            struct pid_stat p = {.pid = 60};
            os_cmdline = cmdlines[j];
            update_pid_comm(&p, names[i]);
            CHECK(strcmp(string2str(p.comm_orig), names[i]) == 0);
            CHECK(strcmp(string2str(p.comm), names[i]) == 0);
            CHECK(!pid_match_check(&p, &bare_worker));
            APPS_MATCH exact = pid_match_create(names[i]);
            CHECK(pid_match_check(&p, &exact));
            pid_match_cleanup(&exact);
            clear_identity(&p);
        }
    }
    pid_match_cleanup(&bare_worker);
    return true;
}

static bool test_derived_metadata(void) {
    struct pid_stat p = {.pid = 600};
    global_iterations_counter = 1;
    os_cmdline = "python /proc/self/stat";
    update_pid_comm(&p, "python");
    CHECK(strcmp(string2str(p.comm), "stat") == 0);
    update_pid_cmdline(&p, "python /proc/self/status");
    CHECK(strcmp(string2str(p.comm), "status") == 0);
    managed_list_add(&tree.managers, "*--manager*");
    managed_list_add(&tree.aggregators, "*--aggregate*");
    update_pid_cmdline(&p, "python /proc/self/status --manager --aggregate");
    CHECK(p.is_manager && p.is_aggregator);
    update_pid_cmdline(&p, "python /proc/self/status");
    CHECK(!p.is_manager && !p.is_aggregator);
    clear_identity(&p);

    // Windows supplies these fields in the opposite order.
    struct pid_stat early = {0};
    update_pid_cmdline(&early, "/bin/worker");
    CHECK(!early.comm_orig && !early.comm);
    proc_pid_cmdline_is_needed = false;
    update_pid_comm(&early, "worker");
    CHECK(strcmp(string2str(early.comm), "worker") == 0);
    proc_pid_cmdline_is_needed = true;
    clear_identity(&early);
    return true;
}

static bool test_inherited_assignments(void) {
    struct target *old = get_apps_groups_target("*--old*", NULL, "old");
    struct target *new = get_apps_groups_target("*--new*", NULL, "new");
    struct target *explicit = get_apps_groups_target("explicit", NULL, "explicit");
    struct pid_stat parent = {.pid = 100, .ppid = 1};
    struct pid_stat child = {.pid = 101, .ppid = 100, .parent = &parent};
    struct pid_stat grandchild = {.pid = 102, .ppid = 101, .parent = &child};
    struct pid_stat direct = {.pid = 103, .ppid = 100, .parent = &parent};
    struct pid_stat orphan = {.pid = 104, .ppid = 1};
    struct pid_stat *all[] = {&grandchild, &child, &direct, &orphan, &parent};
    global_iterations_counter = 1;
    os_cmdline = "/bin/worker --old";
    update_pid_comm(&parent, "worker");
    for(size_t i = 0; i < 4; i++) {
        os_cmdline = "unmatched";
        update_pid_comm(all[i], all[i] == &direct ? "explicit" : "child");
        all[i]->next = all[i + 1];
    }
    pids.all_pids.root = all[0];
    assign_a_target_to_all_processes();
    CHECK(parent.target == old && child.target == old && grandchild.target == old);
    CHECK(direct.target == explicit);
    orphan.target = old;

    update_pid_cmdline(&parent, "/bin/worker --new");
    assign_a_target_to_all_processes();
    CHECK(parent.target == new && child.target == new && grandchild.target == new);
    CHECK(direct.target == explicit && orphan.target == old);

    update_pid_cmdline(&parent, "/bin/worker --none");
    assign_a_target_to_all_processes();
    CHECK(!parent.matched_by_config && parent.target != old && parent.target != new);
    CHECK(child.target == parent.target && grandchild.target == parent.target);

    update_pid_cmdline(&parent, "/bin/worker --manager");
    assign_a_target_to_all_processes();
    CHECK(parent.is_manager && child.target != parent.target && grandchild.target == child.target);
    CHECK(direct.target == explicit && orphan.target == old);
    update_pid_cmdline(&parent, "/bin/worker --new");
    assign_a_target_to_all_processes();
    CHECK(!parent.is_manager && child.target == new && grandchild.target == new);

    size_t matches = targets_assignment_counter;
    update_pid_cmdline(&parent, "/bin/worker --new");
    assign_a_target_to_all_processes();
    CHECK(targets_assignment_counter == matches);

    // A failed scheduled refresh of the parent keeps the group its descendants inherited.
    os_cmdline = NULL;
    cmdline_reads = 0;
    global_iterations_counter = 40;
    update_pid_comm(&parent, "worker");
    CHECK(cmdline_reads == 1);
    assign_a_target_to_all_processes();
    CHECK(strcmp(string2str(parent.cmdline), "/bin/worker --new") == 0);
    CHECK(parent.target == new && child.target == new && grandchild.target == new);
    CHECK(targets_assignment_counter == matches);
    for(size_t i = 0; i < 5; i++) {
        CHECK(!all[i]->identity_changed);
        clear_identity(all[i]);
    }
    pids.all_pids.root = NULL;
    return true;
}

static size_t cgroup_reads_between(struct pid_stat *p, size_t from, size_t to) {
    size_t before = cgroup_reads;
    for(global_iterations_counter = from; global_iterations_counter <= to; global_iterations_counter++)
        apps_pid_cgroup_refresh(p, NULL);
    return cgroup_reads - before;
}

static bool test_cgroup_refresh_schedule(void) {
    struct pid_stat p = {.pid = 65};
    update_every = 1;
    cgroup_reads = 0;
    os_cgroup = "/system.slice/a.service";

    // First sight: unknown path, read immediately; then once per 30 iterations, on the PID's phase (65 % 30 = 5).
    CHECK(cgroup_reads_between(&p, 100, 100) == 1);
    CHECK(p.cgroup_next_read_iteration == 125);
    CHECK(cgroup_reads_between(&p, 101, 124) == 0);
    CHECK(cgroup_reads_between(&p, 125, 125) == 1 && p.cgroup_next_read_iteration == 155);

    // A due read skipped by an earlier collection failure happens on the next collected iteration.
    CHECK(cgroup_reads_between(&p, 157, 157) == 1 && p.cgroup_next_read_iteration == 185);

    // A cgroup move without exec is picked up by the periodic read.
    os_cgroup = "/user.slice/session-1.scope";
    CHECK(cgroup_reads_between(&p, 158, 184) == 0);
    CHECK(strcmp(string2str(p.cgroup_path), "/system.slice/a.service") == 0);
    CHECK(cgroup_reads_between(&p, 185, 185) == 1);
    CHECK(strcmp(string2str(p.cgroup_path), os_cgroup) == 0);

    // A failed read clears the path, and it is retried on every iteration until it succeeds.
    os_cgroup = NULL;
    CHECK(cgroup_reads_between(&p, 215, 217) == 3 && !p.cgroup_path);
    os_cgroup = "/user.slice/session-1.scope";
    CHECK(cgroup_reads_between(&p, 218, 218) == 1 && p.cgroup_path);
    CHECK(cgroup_reads_between(&p, 219, 244) == 0);

    // A comm change (exec) arms a burst of reads, then the periodic schedule resumes.
    global_iterations_counter = 250;
    update_pid_comm(&p, "first");
    CHECK(p.cgroup_burst_reads == APPS_PID_CGROUP_BURST_READS);
    CHECK(cgroup_reads_between(&p, 250, 252) == APPS_PID_CGROUP_BURST_READS && !p.cgroup_burst_reads);
    CHECK(cgroup_reads_between(&p, 253, 274) == 0);
    update_pid_comm(&p, "first");
    CHECK(!p.cgroup_burst_reads);
    update_pid_comm(&p, "second");
    CHECK(p.cgroup_burst_reads == APPS_PID_CGROUP_BURST_READS);

    // The bound is in seconds: every 3 iterations at update_every 10, every iteration above 30 seconds.
    p.cgroup_burst_reads = 0;
    update_every = 10;
    CHECK(cgroup_reads_between(&p, 300, 300) == 1 && p.cgroup_next_read_iteration == 302);
    CHECK(cgroup_reads_between(&p, 301, 310) == 3);
    update_every = 45;
    CHECK(cgroup_reads_between(&p, 311, 315) == 5);
    update_every = 1;

    string_freez(p.cgroup_path);
    clear_identity(&p);
    os_cgroup = NULL;
    return true;
}

static bool test_cgroup_refresh_spread(void) {
    struct pid_stat processes[300] = {0};
    update_every = 1;
    os_cgroup = "/system.slice/b.service";

    // PIDs first seen together are spread over the refresh period, not read together.
    global_iterations_counter = 1;
    for(size_t i = 0; i < 300; i++) {
        processes[i].pid = 1000 + i;
        apps_pid_cgroup_refresh(&processes[i], NULL);
    }
    for(global_iterations_counter = 2; global_iterations_counter <= 31; global_iterations_counter++) {
        cgroup_reads = 0;
        for(size_t i = 0; i < 300; i++)
            apps_pid_cgroup_refresh(&processes[i], NULL);
        CHECK(cgroup_reads == 10);
    }
    for(size_t i = 0; i < 300; i++)
        string_freez(processes[i].cgroup_path);
    os_cgroup = NULL;
    return true;
}

// JVM charts select their history from these cgroups, so JVM candidates and docker-init are never stale.
static bool test_cgroup_refresh_jvm(void) {
    struct {
        const char *comm;
        size_t reads; // over 20 iterations without a periodic read, JVM monitoring enabled
    } cases[] = {{"java", 20}, {"docker-init", 20}, {"javac", 0}, {"systemd", 0}};
    update_every = 1;

    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        struct pid_stat p = {.pid = 65};
        os_cgroup = "/system.slice/d.service";
        global_iterations_counter = 100;
        update_pid_comm(&p, cases[i].comm);
        CHECK(cgroup_reads_between(&p, 100, 102) == 3);
        CHECK(cgroup_reads_between(&p, 103, 122) == 0);

        apps_jvm_enabled = true;
        CHECK(cgroup_reads_between(&p, 103, 122) == cases[i].reads);
        os_cgroup = "/system.slice/e.service";
        (void)cgroup_reads_between(&p, 123, 123);
        CHECK((strcmp(string2str(p.cgroup_path), os_cgroup) == 0) == (cases[i].reads != 0));
        apps_jvm_enabled = false;

        string_freez(p.cgroup_path);
        clear_identity(&p);
    }
    os_cgroup = NULL;
    return true;
}

static bool collect_at(struct pid_stat *p, size_t iteration) {
    global_iterations_counter = iteration;
    p->read = false;
    return incrementally_collect_data_for_pid_stat(p, NULL) == 1;
}

static bool test_cgroup_refresh_collection(void) {
    struct pid_stat p = {.pid = 65};
    int saved_file_charts = enable_file_charts;
    enable_file_charts = CONFIG_BOOLEAN_NO;
    update_every = 1;
    cgroup_reads = 0;
    os_cgroup = "/system.slice/c.service";

    CHECK(collect_at(&p, 100) && cgroup_reads == 1);
    for(size_t i = 101; i <= 124; i++)
        CHECK(collect_at(&p, i));
    CHECK(cgroup_reads == 1);

    // A failed status read returns before the due cgroup read; the next collected iteration catches up.
    os_status_ok = false;
    CHECK(!collect_at(&p, 125) && cgroup_reads == 1);
    os_status_ok = true;
    CHECK(collect_at(&p, 126) && cgroup_reads == 2 && p.cgroup_next_read_iteration == 155);

    // The same for a failed stat read.
    os_stat_ok = false;
    CHECK(!collect_at(&p, 155) && cgroup_reads == 2);
    os_stat_ok = true;
    CHECK(collect_at(&p, 156) && cgroup_reads == 3);

    string_freez(p.cgroup_path);
    enable_file_charts = saved_file_charts;
    os_cgroup = NULL;
    return true;
}

int main(void) {
    apps_managers_and_aggregators_init();
    if(!test_cgroup_refresh_schedule() || !test_cgroup_refresh_spread() ||
       !test_cgroup_refresh_jvm() || !test_cgroup_refresh_collection())
        return 1;

    if(!test_refresh_schedule() || !test_staggering_and_initial_failure() ||
       !test_failed_read_after_name_change() || !test_empty_read_clears_cmdline() ||
       !test_empty_identity() || !test_literal_parentheses() || !test_derived_metadata() || !test_inherited_assignments())
        return 1;

    managed_list_clear(&tree.managers);
    managed_list_clear(&tree.aggregators);
    managed_list_clear(&tree.interpreters);
    string_freez(KernelAggregator);
    while(apps_groups_root_target) {
        struct target *t = apps_groups_root_target;
        apps_groups_root_target = t->next;
        string_freez(t->id);
        string_freez(t->name);
        string_freez(t->clean_name);
        pid_match_cleanup(&t->match);
        freez(t);
    }
    puts("apps identity tests passed");
    return 0;
}
