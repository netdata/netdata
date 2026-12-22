// SPDX-License-Identifier: GPL-3.0-or-later
// Drive the actual selector, formatter and guarded pipe without starting privileged workers.
#include "../../jvm/publisher.c"
#include "../../jvm/function.c"
#include "../../apps-cgroups-enrichment.h"

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, #test); abort(); } } while (0)

int update_every = 1;
netdata_mutex_t apps_and_stdout_mutex, apps_pids_mutex;
static bool current = true;
static JVM_CACHE *cache;
static uint64_t clock_us;
static int input;

bool jvm_supervisor_current(JVM_SUPERVISOR *s __maybe_unused, const JVM_REPLY *sample) {
    CHECK(sample->job.owner.pid);
    return cache ? jvm_cache_current(cache, sample, clock_us) : current;
}

bool jvm_supervisor_view(JVM_SUPERVISOR *s __maybe_unused, JVM_DISCOVERY *d __maybe_unused) {
    abort();
}

int jvm_supervisor_events(JVM_SUPERVISOR *s __maybe_unused) {
    abort();
}

static const char *name, *image;
void apps_process_enrichment_fill(struct pid_stat *p __maybe_unused, APPS_PROCESS_ENRICHMENT *e) {
    *e = (APPS_PROCESS_ENRICHMENT){0};
    strncpyz(e->docker_container_name, name, sizeof(e->docker_container_name) - 1);
    strncpyz(e->docker_image, image, sizeof(e->docker_image) - 1);
}

static JVM_ROLE role(const char *path, unsigned depth, unsigned pid, const char *comm, bool same) {
    struct pid_stat parent = {.pid = depth == 1 ? 1 : 7, .updated = true, .comm_orig = string_strdupz(comm),
                              .jvm_ns_depth = depth, .jvm_ns_pid = 1, .starttime = 3};
    struct pid_stat p = {.parent = &parent, .ppid = parent.pid, .jvm_ns_depth = depth, .jvm_ns_pid = pid,
                         .starttime = 4, .cgroup_path = string_strdupz(path), .jvm_sightings = 1};
    if (same)
        parent.cgroup_path = p.cgroup_path;
    JVM_ROLE r;
    p.jvm_name = string_strdupz("Standalone");
    jvm_role(&p, &r);
    CHECK(r.scope == JVM_PROCESS ? !strcmp(r.name, "Standalone") : !*r.name);
    string_freez(p.jvm_name);
    string_freez(parent.comm_orig);
    string_freez(p.cgroup_path);
    return r;
}

static void identities(void) {
    const char *path = "/system.slice/docker-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.scope";
    name = "same";
    image = "test:1";
    JVM_ROLE first = role(path, 2, 1, "parent", false);
    CHECK(first.primary && first.scope == JVM_DOCKER && !strcmp(first.container, name));
    CHECK(role(path, 2, 8, "docker-init", true).primary);
    CHECK(!role(path, 2, 8, "docker-init", false).primary);
    CHECK(!role(path, 2, 8, "sh", true).primary);
    CHECK(!role(path, 3, 1, "sh", false).primary);
    CHECK(!role("/system.slice/docker-short.scope", 2, 1, "init", false).primary);
    JVM_ROLE next = role("/docker/1123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
                         2, 1, "parent", false);
    CHECK(next.primary && strcmp(first.key, next.key));
    name = "bad'\nSET x = 1";
    image = "bad\\value";
    JVM_ROLE unsafe = role(path, 2, 1, "parent", false);
    CHECK(!*unsafe.container && !*unsafe.image && !strcmp(first.key, unsafe.key));
    CHECK(!role("/user.slice/a.service", 1, 4, "systemd", false).primary);
    CHECK(!role("/system.slice/a.service/b.service", 1, 4, "systemd", false).primary);
    CHECK(!role("/system.slice/a.service", 1, 4, "sh", false).primary);
    CHECK(!role("/system.slice/a.service", 2, 4, "systemd", false).primary);
    CHECK(role("/system.slice/a.service", 1, 4, "systemd", false).primary);
}

static JVM_ROW reading(unsigned pid, unsigned birth, unsigned sequence) {
    JVM_OWNER owner = {pid, birth, 11};
    JVM_SIGNAL one = {JVM_SIGNAL_PRESENT, 1};
    return (JVM_ROW){.confirmed = true, .eligible = true, .sequence = sequence, .owner = owner,
        .attempt = JVM_ACCEPTED, .sample = {.job = {.owner = owner, .scan = 1}, .observed = {10, 1700000000123455ULL + sequence},
            .data = {.heap_used_bytes = {JVM_SIGNAL_PRESENT, INT64_MAX}, .live_threads = one,
                     .loaded_classes = one, .young_collections = one, .full_collections = one,
                     .g1_concurrent_phases = one}}};
}

static void next_reading(JVM_ROW *row) {
    row->sequence++;
    row->sample.observed.wall_us++;
}

static const char *drain(bool expected) {
    static char data[PIPE_BUF + 1];
    ssize_t n = read(input, data, PIPE_BUF);
    if (!expected) {
        CHECK(n == -1 && errno == EAGAIN);
        return NULL;
    }
    CHECK(n > 0 && n < PIPE_BUF && data[n - 1] == '\n');
    data[n] = '\0';
    return data;
}

static void *blocked_function(void *arg) {
    bool *cancelled = arg;
    usec_t stop = now_monotonic_usec() + (cancelled ? 5 * USEC_PER_SEC : 30000);
    bool active = false;
    function_jvm("blocked", "jvm info", &stop, cancelled ? cancelled : &active, NULL,
                 cancelled ? JVM_ACCESS : 0, NULL, NULL);
    return NULL;
}

static void function_deadline(void) {
    usec_t stop = now_monotonic_usec() - 1;
    bool cancelled = false;
    function_jvm("expired", "jvm info", &stop, &cancelled, NULL, JVM_ACCESS, NULL, NULL);
    drain(false);
    stop = now_monotonic_usec() + USEC_PER_SEC;
    cancelled = true;
    function_jvm("cancelled", "jvm", &stop, &cancelled, NULL, 0, NULL, NULL);
    drain(false);

    // Both paths must leave the worker while the ordinary scan still owns stdout.
    netdata_mutex_lock(&apps_and_stdout_mutex);
    pthread_t thread;
    cancelled = false;
    CHECK(!pthread_create(&thread, NULL, blocked_function, &cancelled));
    poll(NULL, 0, 30);
    __atomic_store_n(&cancelled, true, __ATOMIC_RELAXED);
    CHECK(!pthread_join(thread, NULL));
    CHECK(!pthread_create(&thread, NULL, blocked_function, NULL));
    CHECK(!pthread_join(thread, NULL));
    netdata_mutex_unlock(&apps_and_stdout_mutex);
    drain(false);
}

static void host_lifecycle(void) {
    static PUBLISHER p = {.pipe = true};
    JVM_DISCOVERY *d = &p.report.discovery;
    d->view.scan = (JVM_SCAN){.revision = 1, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    d->idle = true;
    summary(&p);
    drain(false);

    d->idle = false;
    d->view.count = 1;
    d->view.rows[0] = (JVM_ROW){.confirmed = true, .attempt = JVM_NO_FILE};
    netdata_mutex_lock(&apps_and_stdout_mutex);
    summary(&p);
    netdata_mutex_unlock(&apps_and_stdout_mutex);
    drain(false);
    summary(&p);
    const char *created = drain(true);
    CHECK(strstr(created, "FUNCTION GLOBAL \"jvm\" ") && strstr(created, "CHART jvm.coverage "));
    CHECK(strstr(created, "SET unavailable = 1\n"));
    d->view.count = 0;
    summary(&p);
    const char *grace = drain(true);
    CHECK(!strstr(grace, "FUNCTION") && strstr(grace, "BEGIN jvm.coverage"));

    d->idle = true;
    jvm_publisher_scanning(2);
    summary(&p);
    drain(false);
    d->view.scan.revision++;
    summary(&p);
    const char *removed = drain(true);
    CHECK(strstr(removed, "FUNCTION_DEL GLOBAL \"jvm\"\n"));
    CHECK(!strstr(removed, "BEGIN "));
    const char *names[] = {"discovery", "reader", "omissions", "coverage", "reader_failures"};
    for (size_t i = 0; i < sizeof(names) / sizeof(names[0]); i++) {
        char chart[64];
        snprintf(chart, sizeof(chart), "CHART jvm.%s ", names[i]);
        const char *line = strstr(removed, chart);
        CHECK(line && strstr(line, "'obsolete'") && strstr(line, "'obsolete'") < strchr(line, '\n'));
    }
    summary(&p);
    drain(false);

    d->idle = false;
    d->failures.exits = 3;
    summary(&p);
    const char *restored = drain(true);
    CHECK(strstr(restored, "FUNCTION GLOBAL \"jvm\" ") && strstr(restored, "CHART jvm.reader_failures "));
    CHECK(strstr(restored, "SET exits = 3\n"));
}

static void service_lifecycle(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    JVM_ROLE *roles = r->discovery.roles;
    roles[0] = roles[1] = role("/system.slice/sample.service", 1, 12, "systemd", false);
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    v->rows[0] = reading(12, 21, 1);
    v->rows[1] = reading(13, 30, 2);
    v->rows[1].eligible = false;
    v->rows[1].attempt = JVM_DENIED;
    v->count = 2;
    v->membership_complete = true;
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_UNCERTAIN);
    v->count = 1;
    v->membership_complete = false;
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_UNCERTAIN);
    drain(false);
    v->membership_complete = true;
    publish_row(&p, 0);
    const char *out = drain(true);
    CHECK(strstr(out, "CLABEL service_name 'sample.service'") && strstr(out, "END 1700000000 123456 1\n"));
    CHECK(strstr(out, "SET estimated = 9223372036854775807\n") && strstr(out, "DIMENSION young '' incremental"));
    CHECK(strstr(out, "SET started = 210\n") && r->owners[0].baseline);
    char key[JVM_HISTORY_KEY_SIZE];
    memcpy(key, r->owners[0].key, sizeof(key));
    publish_row(&p, 0);
    drain(false);

    v->rows[0] = reading(12, 21, 3);
    v->rows[0].sample.data.heap_used_bytes = (JVM_SIGNAL){0};
    v->rows[0].sample.data.full_collections = (JVM_SIGNAL){0};
    publish_row(&p, 0);
    CHECK(!r->owners[0].baseline);
    out = drain(true);
    CHECK(!strstr(out, "heap_used") && !strstr(out, "SET full") && strstr(out, "SET young"));
    CHECK(coverage(r, 0) == PARTIAL);

    v->rows[0] = reading(12, 31, 4);
    v->membership_complete = false;
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_UNCERTAIN);
    drain(false);
    v->membership_complete = true;
    retire_absent(&p);
    publish_row(&p, 0);
    CHECK(!strcmp(key, r->owners[0].key) && r->owners[0].baseline);
    out = drain(true);
    CHECK(!strstr(out, "obsolete") && strstr(out, "SET started = 310"));
    next_reading(&v->rows[0]);
    current = false;
    publish_row(&p, 0);
    current = true;
    publish_row(&p, 0);
    drain(false);

    v->count = 0;
    v->membership_complete = false;
    retire_absent(&p);
    drain(false);
    v->membership_complete = true;
    retire_absent(&p);
    CHECK(strstr(drain(true), "obsolete"));
}

static void process_lifecycle(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    JVM_ROLE *roles = r->discovery.roles;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    v->membership_complete = true;
    v->count = 1;
    roles[0] = (JVM_ROLE){.sightings = 2, .name = "OrdersServer"};
    v->rows[0] = reading(13, 41, 6);
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_OBSERVING);
    drain(false);
    roles[0].sightings = 3;
    publish_row(&p, 0);
    CHECK(r->owners[0].key[0] == 'p');
    CHECK(strstr(drain(true), "CLABEL jvm_name 'OrdersServer' 1\n"));
    char key[JVM_HISTORY_KEY_SIZE];
    memcpy(key, r->owners[0].key, sizeof(key));
    roles[0] = role("/system.slice/sample.service", 1, 13, "systemd", false);
    next_reading(&v->rows[0]);
    publish_row(&p, 0);
    CHECK(!strcmp(key, r->owners[0].key));
    const char *redefined = drain(true);
    CHECK(strstr(redefined, "CLABEL service_name") && !strstr(redefined, "CLABEL jvm_name"));

    v->rows[0] = reading(13, 43, 8);
    roles[0] = (JVM_ROLE){.sightings = 3};
    retire_absent(&p);
    CHECK(strstr(drain(true), "obsolete"));
    publish_row(&p, 0);
    CHECK(strcmp(key, r->owners[0].key));
    drain(true);
}

static void output_pressure(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    v->membership_complete = true;
    v->count = 1;
    r->discovery.roles[0].sightings = JVM_PROCESS_SIGHTINGS;
    v->rows[0] = reading(13, 43, 1);
    publish_row(&p, 0);
    drain(true);

    r->discovery.failures = (JVM_READER_FAILURES){
        .timeouts = 1, .exits = 2, .invalid_replies = 3, .startup = 4, .transport = 5,
    };
    summary(&p);
    const char *summary_text = drain(true);
    CHECK(strstr(summary_text, "BEGIN jvm.coverage"));
    CHECK(strstr(summary_text, "CHART jvm.reader_failures "));
    CHECK(strstr(summary_text, "DIMENSION timeouts '' absolute 1 1\n"));
    CHECK(strstr(summary_text, "BEGIN jvm.reader_failures\nSET timeouts = 1\nSET exits = 2\n"
                         "SET invalid_replies = 3\nSET startup = 4\nSET transport = 5\nEND\n"));

    int flags = fcntl(STDOUT_FILENO, F_GETFL);
    CHECK(fcntl(STDOUT_FILENO, F_SETFL, flags | O_NONBLOCK) == 0);
    char fill[PIPE_BUF] = {0};
    while (write(STDOUT_FILENO, fill, sizeof(fill)) > 0) {
        // Fill the pipe to simulate a slow consumer.
    }
    CHECK(errno == EAGAIN && fcntl(STDOUT_FILENO, F_SETFL, flags) == 0);
    JVM_ROW *row = &v->rows[0];
    next_reading(row);
    uint64_t before = r->dropped;
    publish_row(&p, 0);
    CHECK(r->dropped == before + 1);
    r->discovery.failures.timeouts++;
    summary(&p);
    CHECK(r->dropped == before + 2);
    CHECK(fcntl(STDOUT_FILENO, F_GETFL) == flags);
    while (read(input, fill, sizeof(fill)) > 0) {
        // Drain all queued data before the next assertion.
    }
    publish_row(&p, 0);
    drain(false);
    summary(&p);
    CHECK(strstr(drain(true), "BEGIN jvm.reader_failures\nSET timeouts = 2\n"));
    next_reading(row);
    publish_row(&p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm."));
}

static void contenders(PUBLISHER *p) {
    JVM_REPORT *r = &p->report;
    JVM_VIEW *v = &r->discovery.view;
    JVM_ROLE *roles = r->discovery.roles;
    roles[0] = role("/system.slice/sample.service", 1, 21, "systemd", false);
    roles[0].sightings = 3;
    roles[1] = roles[0];
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    v->count = 2;
    v->membership_complete = true;
    v->rows[0] = reading(21, 100, 1);
    v->rows[1] = reading(22, 200, 2);
    for (size_t i = 0; i < v->count; i++) {
        publish_row(p, i);
        CHECK(r->owners[i].state == JVM_ADMITTED && r->owners[i].key[0] == 'p');
        CHECK(strstr(drain(true), "BEGIN jvm.p"));
    }
    CHECK(strcmp(r->owners[0].key, r->owners[1].key));
    v->count = 1;
    next_reading(&v->rows[0]);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm.p"));

    // A verified incumbent survives a new claimant. Once it exits, the
    // other JVM already has its own process history and cannot inherit.
    v->count = 0;
    retire_absent(p);
    drain(true);
    v->count = 1;
    v->rows[0] = reading(23, 300, 4);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm.s"));
    v->count = 2;
    v->rows[1] = reading(24, 400, 5);
    next_reading(&v->rows[0]);
    publish_row(p, 1);
    CHECK(strstr(drain(true), "BEGIN jvm.p"));
    publish_row(p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm.s"));
    v->count = 1;
    v->rows[0] = v->rows[1];
    retire_absent(p);
    const char *out = drain(true);
    CHECK(strstr(out, "CHART jvm.s") && strstr(out, "obsolete") && !strstr(out, "CHART jvm.p"));
    next_reading(&v->rows[0]);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm.p"));
}

static struct pid_stat clipped_pids[JVM_CACHE_MAX];

static void mark_seen(size_t index, JVM_OWNER owner, uint64_t revision) {
    clipped_pids[index] = (struct pid_stat){.pid = (pid_t)owner.pid, .jvm_last_scan = revision,
                                           .jvm_last_birth = owner.start_ticks, .jvm_last_uid = owner.uid};
}

struct pid_stat *find_pid_entry(pid_t pid) {
    for (size_t i = 0; i < JVM_CACHE_MAX; i++)
        if (clipped_pids[i].pid == pid)
            return &clipped_pids[i];
    return NULL;
}

static void clipped(PUBLISHER *p) {
    JVM_REPORT *r = &p->report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    v->capacity_loss = v->scan.deferred = 1;
    v->count = JVM_CACHE_MAX;
    jvm_publisher_scanning(v->scan.revision);
    for (size_t i = 0; i < v->count; i++) {
        char path[64];
        snprintf(path, sizeof(path), "/system.slice/unit%zu.service", i);
        r->discovery.roles[i] = role(path, 1, i + 25, "systemd", false);
        r->discovery.roles[i].sightings = 3;
        v->rows[i] = reading(i + 25, 100, i + 1);
        mark_seen(i, v->rows[i].owner, v->scan.revision);
        publish_row(p, i);
        CHECK(r->owners[i].state == JVM_ADMITTED && r->owners[i].key[0] == 'p');
        drain(true);
    }
    // Rotating a live JVM out of the selected window cannot free its slot.
    JVM_OWNER previous = v->rows[0].owner;
    v->rows[0] = reading(999, 300, 101);
    retire_absent(p);
    publish_row(p, 0);
    CHECK(r->owners[0].state == JVM_LIMITED && owner_history(p, previous));
    drain(false);

    // Reuse of that PID is evidence of departure only in a fresh, complete scan.
    clipped_pids[0].jvm_last_birth++;
    v->scan.revision = 2;
    jvm_publisher_scanning(2);
    v->scan.state = JVM_SCAN_PARTIAL;
    retire_absent(p);
    v->scan.state = JVM_SCAN_COMPLETE;
    v->scan_expired = true;
    retire_absent(p);
    v->scan_expired = false;
    jvm_publisher_scanning(3);
    retire_absent(p);
    CHECK(owner_history(p, previous));
    drain(false);

    v->scan.revision = 3;
    for (size_t i = 0; i < JVM_CACHE_MAX; i++)
        clipped_pids[i].jvm_last_scan = 3;
    v->rows[0].sample.job.scan = 3;
    retire_absent(p);
    CHECK(!owner_history(p, previous));
    CHECK(strstr(drain(true), "obsolete"));
    publish_row(p, 0);
    CHECK(r->owners[0].state == JVM_ADMITTED && r->owners[0].key[0] == 'p');
    drain(true);
}

static void replace(PUBLISHER *p, bool contend) {
    jvm_publisher_scanning(1);
    JVM_REPORT *r = &p->report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    v->count = 1;
    v->membership_complete = true;
    r->discovery.roles[0] = role("/system.slice/restarted.service", 1, 12, "systemd", false);
    JVM_ROW *row = &v->rows[0];
    *row = reading(12, 21, 1);
    row->sample.data.g1_concurrent_phases = (JVM_SIGNAL){0};
    publish_row(p, 0);
    CHECK(strstr(drain(true), "BEGIN jvm.s"));
    unsigned previous = r->owners[0].defined;
    CHECK(previous && !(previous & (1U << PHASES)));
    memset(r->owners, 0, sizeof(r->owners));
    *row = reading(12, 31, 2);
    if (contend) {
        netdata_mutex_lock(&apps_and_stdout_mutex);
        publish_row(p, 0);
        summary(p);
        netdata_mutex_unlock(&apps_and_stdout_mutex);
        CHECK(r->owners[0].state == JVM_OUTPUT_LOST && r->dropped == 2);
        CHECK(r->owners[0].defined == previous);
        memset(r->owners, 0, sizeof(r->owners));
        publish_row(p, 0);
        CHECK(r->owners[0].defined == previous);
        drain(false);
    }
    else {
        row->sample.data.young_collections = row->sample.data.full_collections =
            row->sample.data.g1_concurrent_phases = (JVM_SIGNAL){0};
        publish_row(p, 0);
        CHECK(!strstr(drain(true), "SET young"));
    }
    *row = reading(12, 31, 3);
    row->sample.data.young_collections = row->sample.data.full_collections = (JVM_SIGNAL){0};
    publish_row(p, 0);
    CHECK(strstr(drain(true), "SET phases") && r->owners[0].baseline);
    CHECK(r->owners[0].defined == (previous | (1U << PHASES)));
    next_reading(row);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "SET phases") && !r->owners[0].baseline);
    *row = reading(12, 31, 5);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "SET full") && r->owners[0].baseline);
    next_reading(row);
    publish_row(p, 0);
    CHECK(strstr(drain(true), "SET young") && !r->owners[0].baseline);
}

static uint64_t wall_step_back;

static JVM_TIME at(uint64_t us) {
    return (JVM_TIME){us, us + 1700000000000000ULL - wall_step_back};
}

// Exercise the actual cache and guarded pipe, with one slot so a second candidate forces rotation.
static JVM_REPLY scan_owner(PUBLISHER *p, unsigned revision, JVM_OWNER owner, const char *path,
                            JVM_SCAN_STATE state, size_t deferred, uint64_t ticks) {
    uint64_t t = revision * USEC_PER_SEC;
    JVM_SCAN scan = {7, revision, t, state, 1, 0, deferred};
    // These one-slot rotation cases keep both processes alive throughout the clipped scans.
    if (deferred) {
        mark_seen(0, owner, revision);
        mark_seen(1, p->histories[0].owner, revision);
    }
    JVM_DISCOVERY *d = &p->report.discovery;
    d->roles[0] = role(path, 1, owner.pid, "systemd", false);
    jvm_publisher_scanning(revision);
    CHECK(jvm_cache_scan(cache, scan, &owner, d->roles));
    JVM_REPLY reply = {.observed = at(t + 10000), .data = {
        .java_major = 21, .policy = JVM_GC_G1, .live_threads = {JVM_SIGNAL_PRESENT, 7},
        .loaded_classes = {JVM_SIGNAL_PRESENT, 4000}, .heap_used_bytes = {JVM_SIGNAL_PRESENT, revision * 111},
        .young_collections = {JVM_SIGNAL_PRESENT, 0}, .full_collections = {JVM_SIGNAL_MISSING, 0},
        .g1_concurrent_phases = {JVM_SIGNAL_INVALID, 0}, .ticks = {JVM_SIGNAL_PRESENT, ticks},
    }};
    CHECK(jvm_cache_begin(cache, owner, at(t + 1000), &reply.job));
    clock_us = t + 20000;
    return reply;
}

static void publish_cached(PUBLISHER *p) {
    jvm_cache_view(cache, clock_us, &p->report.discovery.view);
    retire_absent(p);
    memset(p->report.owners, 0, sizeof(p->report.owners));
    publish_row(p, 0);
}

static void check_live_sample(PUBLISHER *p, const char *progress, bool available);

static void cached_service_change(void) {
    static PUBLISHER p = {.pipe = true};
    const JVM_OWNER owner = {41, 101, 1000};
    const char *a = "/system.slice/a.service", *b = "/system.slice/b.service";
    cache = jvm_cache_create(7, 1, USEC_PER_SEC);
    CHECK(cache && jvm_cache_reader(cache, 1, JVM_READER_ONLINE));
    JVM_REPLY reply = scan_owner(&p, 1, owner, a, JVM_SCAN_COMPLETE, 0, 1);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 111\n"));
    char key[JVM_HISTORY_KEY_SIZE];
    memcpy(key, p.report.owners[0].key, sizeof(key));

    reply = scan_owner(&p, 2, owner, b, JVM_SCAN_PARTIAL, 0, 2);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    drain(false);
    CHECK(p.report.owners[0].state == JVM_UNCERTAIN);

    // Reconfirm A while its new read is pending. B's reading must not reach A or Live.
    reply = scan_owner(&p, 3, owner, a, JVM_SCAN_COMPLETE, 0, 3);
    publish_cached(&p);
    drain(false);
    JVM_ROW *row = &p.report.discovery.view.rows[0];
    CHECK(row->pending && !row->eligible && row->sample.job.scan == 2);
    check_live_sample(&p, NULL, false);
    CHECK(!strcmp(key, p.report.owners[0].key) && p.report.owners[0].defined);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 333\n"));

    // A publisher wakeup may be delayed across a scan of the same role.
    reply = scan_owner(&p, 4, owner, a, JVM_SCAN_COMPLETE, 0, 4);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    scan_owner(&p, 5, owner, a, JVM_SCAN_PARTIAL, 0, 5);
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 444\n"));
    jvm_cache_destroy(cache);
    cache = NULL;
}

static void failed_retry(PUBLISHER *p, unsigned revision, JVM_OWNER owner, const char *path) {
    JVM_REPLY retry = scan_owner(p, revision, owner, path, JVM_SCAN_COMPLETE, 1, 0);
    CHECK(jvm_cache_fail(cache, &retry.job, JVM_NO_FILE));
    publish_cached(p);
    drain(false);
    CHECK(p->report.discovery.view.rows[0].attempt == JVM_NO_FILE);
    check_live_sample(p, "Unknown", false);
}

static void clock_step_after_rotation(void) {
    static PUBLISHER p = {.pipe = true};
    const char *path = "/system.slice/a.service";
    JVM_OWNER owner = {41, 101, 1000}, other = {42, 102, 1000};
    cache = jvm_cache_create(7, 1, USEC_PER_SEC);
    CHECK(cache && jvm_cache_reader(cache, 1, JVM_READER_ONLINE));
    JVM_REPLY reply = scan_owner(&p, 1, owner, path, JVM_SCAN_COMPLETE, 0, 10);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "END 1700000001 10000 1\n"));

    // The clock steps back between jobs. The new slot has no previous wall time.
    scan_owner(&p, 2, other, path, JVM_SCAN_COMPLETE, 1, 0);
    wall_step_back = 3 * USEC_PER_SEC;
    for (unsigned i = 3; i <= 4; i++) {
        reply = scan_owner(&p, i, owner, path, JVM_SCAN_COMPLETE, 1, 10 + i);
        CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
        publish_cached(&p);
        CHECK(p.report.discovery.view.rows[0].attempt == JVM_BAD_RESULT);
        check_live_sample(&p, "Unknown", false);
        drain(false);
    }
    failed_retry(&p, 5, owner, path);

    reply = scan_owner(&p, 6, owner, path, JVM_SCAN_COMPLETE, 1, 16);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "END 1700000003 10000 1\n"));
    check_live_sample(&p, "Advancing", true);
    publish_cached(&p);
    check_live_sample(&p, "Advancing", true);
    drain(false);
    wall_step_back = 0;
    jvm_cache_destroy(cache);
    cache = NULL;
}

static void stalled_rotation(void) {
    static PUBLISHER p = {.pipe = true};
    const char *path = "/system.slice/a.service";
    JVM_OWNER owner = {41, 101, 1000}, other = {42, 102, 1000};
    cache = jvm_cache_create(7, 1, USEC_PER_SEC);
    CHECK(cache && jvm_cache_reader(cache, 1, JVM_READER_ONLINE));
    for (unsigned i = 1; i <= 7; i++) {
        bool rotated = i == 4 || i == 6;
        JVM_REPLY reply = scan_owner(&p, i, rotated ? other : owner, path, JVM_SCAN_COMPLETE, i >= 4, 520);
        CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
        publish_cached(&p);
        drain(i < 3);
        if (!rotated && i >= 3) {
            JVM_ROW *row = &p.report.discovery.view.rows[0];
            CHECK(!row->eligible && row->progress == JVM_PROGRESS_STALLED);
            CHECK(coverage(&p.report, 0) == EXPIRED);
            check_live_sample(&p, "Stalled", false);
            publish_cached(&p);
            drain(false);
            CHECK(!row->eligible && row->progress == JVM_PROGRESS_STALLED);
        }
    }

    JVM_REPLY reply = scan_owner(&p, 8, owner, path, JVM_SCAN_COMPLETE, 0, 521);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 888\n"));
    owner.start_ticks++;
    // A replacement may have no timer at admission, then start reporting lower ticks.
    reply = scan_owner(&p, 9, owner, path, JVM_SCAN_COMPLETE, 0, 0);
    reply.data.ticks = (JVM_SIGNAL){JVM_SIGNAL_MISSING, 0};
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 999\n"));
    CHECK(p.report.discovery.view.rows[0].progress == JVM_PROGRESS_UNKNOWN);
    reply = scan_owner(&p, 10, owner, path, JVM_SCAN_COMPLETE, 0, 10);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 1110\n"));

    scan_owner(&p, 11, other, path, JVM_SCAN_COMPLETE, 1, 0);
    reply = scan_owner(&p, 12, owner, path, JVM_SCAN_COMPLETE, 1, 1);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    drain(false);
    CHECK(p.report.discovery.view.rows[0].attempt == JVM_BAD_RESULT);

    // The slot sees 1 -> 2, but both readings are below the retained value of 10.
    reply = scan_owner(&p, 13, owner, path, JVM_SCAN_COMPLETE, 1, 2);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    drain(false);
    CHECK(p.report.discovery.view.rows[0].attempt == JVM_BAD_RESULT);
    check_live_sample(&p, "Unknown", false);
    failed_retry(&p, 14, owner, path);

    // An advancing timer on the first read after rotation must also be visible in Live.
    scan_owner(&p, 15, other, path, JVM_SCAN_COMPLETE, 1, 0);
    reply = scan_owner(&p, 16, owner, path, JVM_SCAN_COMPLETE, 1, 11);
    CHECK(jvm_cache_finish(cache, &reply, at(clock_us)));
    publish_cached(&p);
    CHECK(strstr(drain(true), "SET estimated = 1776\n"));
    check_live_sample(&p, "Advancing", true);
    publish_cached(&p);
    drain(false);
    check_live_sample(&p, "Advancing", true);
    jvm_cache_destroy(cache);
    cache = NULL;
}

static void moved_service(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    JVM_ROLE *roles = r->discovery.roles;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 10000000, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    v->count = 1;
    v->membership_complete = true;
    v->rows[0] = reading(12, 21, 1);
    roles[0] = role("/system.slice/a.service", 1, 12, "systemd", false);
    publish_row(&p, 0);
    CHECK(strstr(drain(true), "CLABEL service_name 'a.service'"));

    // Incomplete discovery and missing parent evidence cannot establish a change.
    roles[0] = role("/system.slice/b.service", 1, 12, "systemd", false);
    v->membership_complete = false;
    retire_absent(&p);
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_UNCERTAIN);
    v->membership_complete = true;
    roles[0].primary = false;
    retire_absent(&p);
    publish_row(&p, 0);
    drain(false);

    // Do not attribute the previous scan's observation to the new service.
    roles[0].primary = true;
    v->scan.revision++;
    jvm_publisher_scanning(2);
    retire_absent(&p);
    CHECK(strstr(drain(true), "obsolete"));
    publish_row(&p, 0);
    drain(false);
    v->rows[0].sample.job.scan = 2;
    next_reading(&v->rows[0]);
    publish_row(&p, 0);
    CHECK(strstr(drain(true), "CLABEL service_name 'b.service'"));
    CHECK(r->owners[0].baseline && r->owners[0].key[0] == 's' && !strcmp(r->owners[0].key + 1, roles[0].key));

    // The successor appears first in this scan. It can inherit the vacated service.
    v->scan.revision++;
    jvm_publisher_scanning(3);
    v->count = 2;
    v->rows[1] = v->rows[0];
    next_reading(&v->rows[1]);
    v->rows[0] = reading(11, 42, 4);
    v->rows[0].sample.job.scan = v->rows[1].sample.job.scan = 3;
    roles[1] = role("/system.slice/c.service", 1, 12, "systemd", false);
    retire_absent(&p);
    drain(false);
    publish_row(&p, 0);
    CHECK(!strstr(drain(true), "obsolete") && r->owners[0].baseline);
    CHECK(!strcmp(r->owners[0].key + 1, roles[0].key));
    publish_row(&p, 1);
    CHECK(strstr(drain(true), "CLABEL service_name 'c.service'") && r->owners[1].baseline);
}

static void returning_service(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .state = JVM_SCAN_COMPLETE};
    v->membership_complete = true;
    jvm_publisher_scanning(1);

    // Service zero leaves, returns, then leaves again. Fill every remaining slot after its return.
    for (unsigned i = 0; i <= JVM_NEW_PER_HOUR; i++) {
        char path[64];
        snprintf(path, sizeof(path), "/system.slice/unit%u.service", i ? i - 1 : 0);
        r->discovery.roles[0] = role(path, 1, 12, "systemd", false);
        v->scan.boot_us = (i + 1) * USEC_PER_SEC;
        v->count = 1;
        v->rows[0] = reading(12, 21 + i, 1);
        publish_row(&p, 0);
        CHECK(r->owners[0].state == JVM_ADMITTED && r->owners[0].key[0] == 's');
        drain(true);
        v->count = 0;
        retire_absent(&p);
        CHECK(strstr(drain(true), "obsolete"));
    }

    r->discovery.roles[0] = role("/system.slice/extra.service", 1, 12, "systemd", false);
    v->count = 1;
    v->rows[0] = reading(13, 500, 1);
    v->scan.boot_us = HOUR_US + USEC_PER_SEC;
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_LIMITED);
    drain(false);
    v->scan.boot_us += USEC_PER_SEC;
    publish_row(&p, 0);
    CHECK(r->owners[0].state == JVM_ADMITTED);
    drain(true);
}

static void limits(PUBLISHER *p) {
    char key[JVM_HISTORY_KEY_SIZE];
    memset(p->starts, 0, sizeof(p->starts));
    for (unsigned i = 0; i < JVM_NEW_PER_HOUR; i++) {
        snprintf(key, sizeof(key), "key%u", i);
        CHECK(admit(p, key, 100));
    }
    CHECK(admit(p, key, 200) && !admit(p, "extra", 200) && admit(p, "extra", 100 + HOUR_US));

    BLOCK b = {0};
    HISTORY h = {.key = "d0123456789abcdef0123456789abcdef"};
    JVM_ROLE labels = {0};
    memset(labels.container, 'c', sizeof(labels.container) - 1);
    memset(labels.image, 'i', sizeof(labels.image) - 1);
    JVM_ROW row = reading(INT32_MAX, 1234567, 1);
    JVM_SIGNAL max = {JVM_SIGNAL_PRESENT, INT64_MAX};
    row.sample.data.loaded_classes = row.sample.data.live_threads = row.sample.data.young_collections =
        row.sample.data.full_collections = row.sample.data.g1_concurrent_phases = max;
    update_every = 3600;
    CHECK(render(&b, &h, &labels, &row.sample) == (1U << CHARTS) - 1);
    fprintf(stderr, "Maximum workload block %zu / %zu bytes\n", b.len, sizeof(b.text));
    CHECK(b.len < sizeof(b.text));

    b = (BLOCK){0};
    labels = (JVM_ROLE){0};
    memset(labels.name, 'n', sizeof(labels.name) - 1);
    CHECK(render(&b, &h, &labels, &row.sample) == (1U << CHARTS) - 1);
    CHECK(b.len < sizeof(b.text));
    const char *cursor = b.text;
    for (unsigned i = 0; i < CHARTS; ++i) {
        cursor = strstr(cursor, "CLABEL jvm_name '");
        CHECK(cursor);
        cursor++;
    }
    fprintf(stderr, "Standalone workload block %zu / %zu bytes\n", b.len, sizeof(b.text));
}

static struct json_object *field(struct json_object *result, const char *path) {
    struct json_object *value;
    if (json_pointer_get(result, path, &value) != 0) {
        fprintf(stderr, "Missing JVM Function field %s\n", path);
        abort();
    }
    return value;
}

static struct json_object *cell(struct json_object *result, size_t row, const char *key) {
    char path[64];
    snprintfz(path, sizeof(path), "/columns/%s/index", key);
    size_t index = json_object_get_int(field(result, path));
    struct json_object *record = json_object_array_get_idx(field(result, "/data"), row);
    CHECK(record && index < json_object_array_length(record));
    return json_object_array_get_idx(record, index);
}

static struct json_object *inventory(JVM_REPORT *report, uint64_t now) {
    BUFFER *wb = buffer_create(4096, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    table(wb, report, now);
    buffer_json_finalize(wb);
    struct json_object *result = json_tokener_parse(buffer_tostring(wb));
    buffer_free(wb);
    CHECK(result);
    return result;
}

static void check_live_sample(PUBLISHER *p, const char *progress, bool available) {
    CLEAN_JSON_OBJECT *result = inventory(&p->report, clock_us);
    if (progress)
        CHECK(!strcmp(json_object_get_string(cell(result, 0, "Progress")), progress));
    CHECK((cell(result, 0, "HeapUsed") != NULL) == available);
    CHECK((cell(result, 0, "LiveThreads") != NULL) == available);
}

static void chart_navigation(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 2000000, .state = JVM_SCAN_COMPLETE};
    v->count = 2;
    jvm_publisher_scanning(1);
    for (size_t i = 0; i < v->count; i++) {
        r->discovery.roles[i].sightings = 3;
        v->rows[i] = reading(42 + i, system_hz, 1);
        v->rows[i].sample.job.started.boot_us = 2000000;
    }

    v->rows[0].sample.data.heap_used_bytes = (JVM_SIGNAL){0};
    v->rows[1].eligible = false;
    publish_row(&p, 0);
    const char *out = drain(true);
    publish_row(&p, 1);
    drain(false);
    CLEAN_JSON_OBJECT *result = inventory(r, 2100000);
    CHECK(!strcmp(json_object_get_string(field(result, "/row_charts/label")), "jvm_id"));
    CHECK(!strcmp(json_object_get_string(field(result, "/row_charts/column")), "ID"));
    CHECK(!strcmp(json_object_get_string(field(result, "/row_charts/title_column")), "Workload"));
    CHECK(!strcmp(json_object_get_string(field(result, "/row_charts/contexts_column")), "ChartContexts"));
    CHECK(json_object_get_boolean(field(result, "/columns/ChartContexts/dummy")));
    CHECK(strstr(out, json_object_get_string(cell(result, 0, "ID"))));
    struct json_object *contexts = cell(result, 0, "ChartContexts");
    CHECK(json_object_array_length(contexts) == CHARTS - 1);
    for (unsigned i = 0; i < CHARTS - 1; i++)
        CHECK(strstr(out, json_object_get_string(json_object_array_get_idx(contexts, i))));
    CHECK(cell(result, 1, "ID") && !cell(result, 1, "ChartContexts"));

    // Keep previously emitted history through a read failure. A first failed write creates none.
    v->rows[0].eligible = false;
    v->rows[1].eligible = true;
    memset(r->owners, 0, sizeof(r->owners));
    publish_row(&p, 0);
    current = false;
    publish_row(&p, 1);
    current = true;
    drain(false);
    CLEAN_JSON_OBJECT *failed = inventory(r, 2100000);
    CHECK(json_object_equal(contexts, cell(failed, 0, "ChartContexts")));
    CHECK(!cell(failed, 1, "ChartContexts"));
    CLEAN_JSON_OBJECT *stale = inventory(r, 4000000);
    CHECK(!cell(stale, 0, "ChartContexts"));
}

static void launch_version(void) {
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    JVM_REPORT *r = &p.report;
    JVM_VIEW *v = &r->discovery.view;
    v->scan = (JVM_SCAN){.revision = 1, .boot_us = 2000000, .state = JVM_SCAN_COMPLETE};
    jvm_publisher_scanning(1);
    v->reader_state = JVM_READER_ONLINE;
    v->count = 1;
    v->rows[0] = reading(42, system_hz, 1);
    JVM_ROLE *role = &r->discovery.roles[0];
    for (unsigned i = 0; i < 3; i++) {
        *role = (JVM_ROLE){.sightings = 1, .name = "Target", .name_min_java = 9};
        v->rows[0].sample.data.java_major = i == 0 ? 0 : i == 1 ? 8 : 11;
        publish_row(&p, 0);
        CLEAN_JSON_OBJECT *result = inventory(r, 2100000);
        CHECK(!strcmp(json_object_get_string(cell(result, 0, "Workload")), i < 2 ? "java (42)" : "Target"));
    }
    role->sightings = 3;
    v->rows[0].sample.data.java_major = 8;
    publish_row(&p, 0);
    CHECK(!strstr(drain(true), "CLABEL jvm_name"));
    strcpy(role->name, "Target");
    v->rows[0].sample.data.java_major = 11;
    next_reading(&v->rows[0]);
    publish_row(&p, 0);
    CHECK(strstr(drain(true), "CLABEL jvm_name 'Target'"));
}

static void check_live_columns(struct json_object *result) {
    CHECK(!strcmp(json_object_get_string(field(result, "/default_sort_column")), "HeapUsed"));
    const char *keys[] = {"Workload", "PID", "Status", "HeapUsed", "RSS", "LiveThreads", "Started",
                          "ID", "Admission", "Read", "Age", "LastRead", "Progress", "Heap", "Young",
                          "Full", "G1Phases", "Threads", "Classes", "Rates", "ChartContexts"};
    size_t count = sizeof(keys) / sizeof(keys[0]);
    CHECK(json_object_array_length(field(result, "/data/0")) == count);
    for (size_t i = 0; i < count; i++) {
        char path[64];
        snprintfz(path, sizeof(path), "/columns/%s", keys[i]);
        struct json_object *col = field(result, path);
        CHECK(json_object_get_int(field(col, "/index")) == (int)i);
        CHECK(json_object_get_boolean(field(col, "/visible")) == (i < 7));
    }
    CHECK(json_object_get_boolean(field(result, "/columns/Workload/sticky")));
    CHECK(!strcmp(json_object_get_string(field(result, "/columns/HeapUsed/units")), "bytes"));
    CHECK(json_object_get_int(field(result, "/columns/RSS/max")) == 16384);
    CHECK(json_object_get_int(field(result, "/columns/HeapUsed/max")) == 1);
}

static void check_live_rows(struct json_object *result) {
    CHECK(!strcmp(json_object_get_string(cell(result, 0, "Workload")), "java (42)"));
    CHECK(!strcmp(json_object_get_string(cell(result, 0, "Status")), "Collecting"));
    CHECK(json_object_is_type(cell(result, 0, "HeapUsed"), json_type_int));
    CHECK(json_object_get_int(cell(result, 0, "HeapUsed")) == 0);
    CHECK(json_object_get_int(cell(result, 0, "RSS")) == 8192);
    CHECK(json_object_get_int64(cell(result, 0, "Started")) == 1700000001000LL);
    CHECK(!strcmp(json_object_get_string(cell(result, 1, "Workload")), "example.service"));
    CHECK(!strcmp(json_object_get_string(cell(result, 1, "Status")), "Partial"));
    CHECK(!cell(result, 1, "HeapUsed") && !cell(result, 1, "RSS"));
    CHECK(json_object_get_int(cell(result, 1, "LiveThreads")) == 1);
    CHECK(!strcmp(json_object_get_string(cell(result, 1, "Heap")), "Unsupported"));
    CHECK(!strcmp(json_object_get_string(cell(result, 2, "Workload")), "worker"));
    CHECK(!strcmp(json_object_get_string(cell(result, 2, "Status")), "No file"));
    CHECK(!cell(result, 2, "HeapUsed") && !cell(result, 2, "LiveThreads"));
    CHECK(json_object_get_int(cell(result, 2, "RSS")) == 16384);
}

static void check_live_failures(JVM_REPORT *report) {
    JVM_VIEW *v = &report->discovery.view;
    static const struct {
        JVM_ATTEMPT attempt;
        const char *reason;
    } errors[] = {
        {JVM_EXPIRED, "Timed out"},
        {JVM_WORKER_EXIT, "Reader exited"},
        {JVM_CHANNEL_ERROR, "Channel error"},
        {JVM_BAD_RESULT, "Invalid response"},
    };
    for (size_t i = 0; i < sizeof(errors) / sizeof(errors[0]); i++) {
        v->rows[2].attempt = errors[i].attempt;
        CLEAN_JSON_OBJECT *failed = inventory(report, 2100000);
        CHECK(!strcmp(json_object_get_string(cell(failed, 2, "Read")), errors[i].reason));
        CHECK(!cell(failed, 2, "HeapUsed"));
    }
    v->rows[2].attempt = JVM_NO_FILE;
    v->reader_state = JVM_READER_LOST;
    CLEAN_JSON_OBJECT *lost = inventory(report, 2100000);
    CHECK(!strcmp(json_object_get_string(field(lost, "/reader")), "Lost"));
    CHECK(!strcmp(json_object_get_string(cell(lost, 2, "Read")), "Lost"));
    v->reader_state = JVM_READER_STOPPED;
    CLEAN_JSON_OBJECT *stopped = inventory(report, 2100000);
    CHECK(!strcmp(json_object_get_string(field(stopped, "/reader")), "Stopped"));
    CHECK(!strcmp(json_object_get_string(cell(stopped, 2, "Read")), "Stopped"));
    v->reader_state = JVM_READER_ONLINE;

    // Time can pass between publishing the cached view and serving the Function.
    CLEAN_JSON_OBJECT *expired = inventory(report, 2600000);
    CHECK(!strcmp(json_object_get_string(cell(expired, 0, "Status")), "Expired"));
    CHECK(!cell(expired, 0, "HeapUsed") && !cell(expired, 0, "LiveThreads"));
    CHECK(json_object_get_int(cell(expired, 0, "RSS")) == 8192);
    v->scan.state = JVM_SCAN_PARTIAL;
    v->rows[0].confirmed = false;
    CLEAN_JSON_OBJECT *partial = inventory(report, 2100000);
    CHECK(!cell(partial, 0, "RSS") && !cell(partial, 0, "LiveThreads"));
    CHECK(json_object_get_int(cell(partial, 2, "RSS")) == 16384);
    v->rows[0].confirmed = true;
    CLEAN_JSON_OBJECT *stale = inventory(report, 3600000);
    CHECK(!strcmp(json_object_get_string(cell(stale, 0, "Status")), "Unconfirmed"));
    CHECK(!cell(stale, 0, "HeapUsed") && !cell(stale, 0, "RSS") && !cell(stale, 0, "LiveThreads"));
}

static void live_table(void) {
    static JVM_REPORT report;
    JVM_VIEW *v = &report.discovery.view;
    v->scan = (JVM_SCAN){.boot_us = 2000000, .state = JVM_SCAN_COMPLETE};
    v->reader_state = JVM_READER_ONLINE;
    v->count = 3;
    report.boot_s = 1700000000;
    for (size_t i = 0; i < v->count; i++) {
        v->rows[i] = reading(42 + i, system_hz, 1);
        v->rows[i].sample.job.started.boot_us = 1000000;
        report.owners[i].state = JVM_ADMITTED;
    }

    struct pid_stat process = {.jvm_rss_collected = true, .jvm_rss_bytes = 8192};
    process.values[PDF_VMRSS] = 65536; // A later status read may refer to another process.
    jvm_role(&process, &report.discovery.roles[0]);
    process.jvm_rss_collected = false;
    jvm_role(&process, &report.discovery.roles[1]);
    report.discovery.roles[2].rss = (JVM_SIGNAL){JVM_SIGNAL_PRESENT, 16384};
    strcpy(report.discovery.roles[1].service, "example.service");
    strcpy(report.discovery.roles[2].container, "worker");
    v->rows[0].sample.data.heap_used_bytes.value = 0;
    v->rows[1].sample.data.heap_used_bytes.state = JVM_SIGNAL_UNSUPPORTED;
    v->rows[2].eligible = false;
    v->rows[2].attempt = JVM_NO_FILE;
    report.owners[2].state = JVM_AWAITING_READ;

    CLEAN_JSON_OBJECT *result = inventory(&report, 2100000);
    check_live_columns(result);
    check_live_rows(result);

    process.jvm_name = string_strdupz("OrdersServer");
    process.cgroup_path = string_strdupz("/");
    process.jvm_rss_collected = true;
    jvm_role(&process, &report.discovery.roles[0]);
    string_freez(process.jvm_name);
    string_freez(process.cgroup_path);
    CLEAN_JSON_OBJECT *named = inventory(&report, 2100000);
    CHECK(!strcmp(json_object_get_string(cell(named, 0, "Workload")), "OrdersServer"));
    check_live_failures(&report);
}

int main(void) {
    int fd[2];
    CHECK(pipe(fd) == 0 && dup2(fd[1], STDOUT_FILENO) >= 0);
    close(fd[1]);
    input = fd[0];
    CHECK(fcntl(input, F_SETFL, O_NONBLOCK) == 0);
    netdata_mutex_init(&apps_and_stdout_mutex);
    netdata_mutex_init(&apps_pids_mutex);
    static PUBLISHER p = {.boot = "boot", .pipe = true};
    identities();
    chart_navigation();
    live_table();
    launch_version();
    host_lifecycle();
    service_lifecycle();
    process_lifecycle();
    output_pressure();
    static PUBLISHER overlap = {.boot = "boot", .pipe = true};
    contenders(&overlap);
    static PUBLISHER capacity = {.boot = "boot", .pipe = true};
    clipped(&capacity);
    static PUBLISHER busy = {.boot = "boot", .pipe = true};
    replace(&busy, true);
    static PUBLISHER partial = {.boot = "boot", .pipe = true};
    replace(&partial, false);
    cached_service_change();
    stalled_rotation();
    clock_step_after_rotation();
    moved_service();
    returning_service();
    function_deadline();
    limits(&p);
    netdata_mutex_destroy(&apps_pids_mutex);
    netdata_mutex_destroy(&apps_and_stdout_mutex);
    close(input);
    fprintf(stderr, "JVM publication tests passed\n");
    return 0;
}
