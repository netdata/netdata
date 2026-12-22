// SPDX-License-Identifier: GPL-3.0-or-later
#include "../../apps_plugin.h"
#include <sys/syscall.h>
#include <sys/wait.h>

static long unavailable;
static unsigned probes;
static long __maybe_unused probe(long number, ...) {
    probes++;
    return number == unavailable ? -1 : 0;
}

#define syscall(...) probe(__VA_ARGS__)
#include "../../jvm/discovery.c"
#undef syscall
#include "../../apps-cgroups-enrichment.h"

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, #test); abort(); } } while (0)

int update_every = 1;
static bool publisher_available;
bool jvm_publisher_start(JVM_SUPERVISOR *s __maybe_unused) {
    return publisher_available;
}
void jvm_publisher_stop(void) {
    // The test publisher never starts a thread.
}
void jvm_publisher_scanning(uint64_t revision __maybe_unused) {
    // Only inventory and cache state are under test.
}
void apps_process_enrichment_fill(struct pid_stat *p __maybe_unused, APPS_PROCESS_ENRICHMENT *e) {
    *e = (APPS_PROCESS_ENRICHMENT){0};
}

// Use the actual inventory and cache without opening synthetic PIDs on the test host.
struct jvm_supervisor {
    JVM_CACHE *cache;
};

struct pid_stat *find_pid_entry(pid_t pid __maybe_unused) {
    return NULL;
}

JVM_SUPERVISOR *jvm_supervisor_start(uint64_t interval) {
    static JVM_SUPERVISOR fixture;
    CHECK(!fixture.cache);
    fixture.cache = jvm_cache_create(1, JVM_CACHE_MAX, interval);
    CHECK(fixture.cache);
    return &fixture;
}

void jvm_supervisor_stop(JVM_SUPERVISOR *s) {
    if (s) {
        jvm_cache_destroy(s->cache);
        s->cache = NULL;
    }
}

bool jvm_supervisor_submit(JVM_SUPERVISOR *s, const JVM_INVENTORY *in) {
    JVM_SCAN scan = in->scan;
    scan.producer = 1;
    CHECK(jvm_cache_scan(s->cache, scan, in->owners, in->roles));
    return true;
}

bool jvm_supervisor_view(JVM_SUPERVISOR *s, JVM_DISCOVERY *out) {
    JVM_TIME now;
    CHECK(jvm_time_now(&now));
    jvm_cache_view(s->cache, now.boot_us, &out->view);
    return true;
}

static void launch_names(void) {
    char name[JVM_NAME_SIZE];
    uint8_t min_java;
#define EXPECT_NAME(args, expected) do { \
    CHECK(jvm_launch_name(args, sizeof(args), name, &min_java)); \
    CHECK(!strcmp(name, expected)); \
} while (0)
#define NO_NAME(args) CHECK(!jvm_launch_name(args, sizeof(args), name, &min_java))

    EXPECT_NAME("/opt/jdk/bin/java\0-Xms32m\0-Xmx128m\0-XX:+UseG1GC\0-Dx=-jar fake.jar\0"
                "--add-opens\0java.base/java.lang=ALL-UNNAMED\0-cp\0dir with space:other\0"
                "com.shop.OrdersServer\0-jar\0argument.jar", "OrdersServer");
    EXPECT_NAME("java\0-javaagent:agent.jar\0-jar\0/private path/orders-api-2.1.jar\0backup.jar", "orders-api-2.1");
    EXPECT_NAME("java\0--class-path=lib\0com.shop.Runner\0@unread", "Runner");
    EXPECT_NAME("java\0-p\0mods\0-m\0shop.orders/shop.Main", "shop.orders");
    EXPECT_NAME("java\0--module=shop.orders", "shop.orders");
    EXPECT_NAME("java\0--module-path=mods\0--module\0shop.orders", "shop.orders");
    EXPECT_NAME("java\0-jar\0abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz01234567890.jar",
                "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz01234567890");
    CHECK(min_java == 0);
    EXPECT_NAME("java\0--add-opens\0shop.orders.Server\0SyntheticArgument", "SyntheticArgument");
    CHECK(min_java == 9);
    EXPECT_NAME("java\0--enable-native-access\0ALL-UNNAMED\0-p\0mods\0-m\0shop.orders", "shop.orders");
    CHECK(min_java == 17);
    NO_NAME("java\0-jar\0abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz012345678901.jar");
    NO_NAME("java\0-jar\0/private path/orders-api-2.1.jar backup.jar");
    NO_NAME("java\0-jar\0app.jar\0secret");
    NO_NAME("java\0-jar\0-Dconfig=/private/SyntheticProperty.jar\0orders-api.jar");
    NO_NAME("java\0org.example.Main\0secret");
    NO_NAME("java\0org.springframework.boot.loader.launch.JarLauncher");
    NO_NAME("java\0@launch.args\0-jar\0argument.jar");
    NO_NAME("java\0-classpath\0@options\0secret");
    NO_NAME("java\0-jar\0@folder/name.jar");
    NO_NAME("java\0-jar\0bad'\nvalue.jar");
    NO_NAME("java\0--unknown\0secret\0org.example.Real");
    NO_NAME("java\0--module=bad/path/Name");
    NO_NAME("java\0src/Example.java\0secret");
    NO_NAME("java\0Example.java\0secret");
    NO_NAME("java\0-cp\0secret");
    NO_NAME("java\0-jar");
    NO_NAME("java\0");
    NO_NAME("notjava\0secret");
    CHECK(!jvm_launch_name("java\0MyClass", sizeof("java\0MyClass") - 1, name, &min_java));
    CHECK(!jvm_launch_name("", 0, name, &min_java));
#undef EXPECT_NAME
#undef NO_NAME
}

static void launch_owner(void) {
    struct pid_stat p = {.comm_orig = string_strdupz("java"), .comm_collected = true, .pid = 78,
                         .uid = 1001, .starttime = 100, .updated = true, .jvm_name_pending = true,
                         .jvm_name = string_strdupz("OrdersServer")};
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(p.jvm_name && !p.jvm_name_pending);
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(p.jvm_name);
    p.starttime++;
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(!p.jvm_name);
    p.jvm_name = string_strdupz("Replacement");
    p.jvm_name_pending = true;
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(p.jvm_name);
    p.uid++;
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(!p.jvm_name);
    p.jvm_name = string_strdupz("Unconfirmed");
    p.jvm_name_pending = true;
    p.updated = false;
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(!p.jvm_name);
    string_freez(p.comm_orig);
}

static void vanished_pid(void) {
    pid_t pid = fork();
    CHECK(pid >= 0);
    if (!pid)
        _exit(0);
    CHECK(waitpid(pid, NULL, 0) == pid);

    struct pid_stat p = {.pid = pid};
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(staged.scan.state == JVM_SCAN_COMPLETE && !staged.scan.omitted);
    p.pid = getpid();
    apps_jvm_scan_pid(&p);
    CHECK(staged.scan.state == JVM_SCAN_PARTIAL && staged.scan.omitted == 1);
}

static void exited_candidates(void) {
    struct pid_stat p = {.comm_orig = string_strdupz("java"), .comm_collected = true, .pid = 78,
                         .uid = 1001, .starttime = 100, .updated = true, .state = 'T'};
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&p);
    CHECK(staged.scan.count == 1);
    update_presence(&staged.scan, staged.scan.boot_us);
    CHECK(!idle);

    // An exited process may remain in procfs until its parent waits for it.
    const char states[] = {'Z', 'X'};
    for (size_t i = 0; i < sizeof(states); i++) {
        p.state = states[i];
        apps_jvm_scan_begin();
        apps_jvm_scan_pid(&p);
        CHECK(!staged.scan.count && staged.scan.state == JVM_SCAN_COMPLETE);
        staged.scan.boot_us += i * JVM_IDLE_GRACE_US;
        update_presence(&staged.scan, staged.scan.boot_us);
    }
    CHECK(idle);
    string_freez(p.comm_orig);
}

static void activation(void) {
    CHECK(!apps_jvm_should_start(NULL));
    CHECK(!apps_jvm_should_start("no"));
    CHECK(!apps_jvm_should_start("invalid"));
    netdata_configured_host_prefix = "/host";
    CHECK(!apps_jvm_should_start("yes"));
    netdata_configured_host_prefix = "";
    CHECK(!probes);

#ifdef JVM_PLATFORM_SUPPORTED
    unavailable = SYS_close_range;
    CHECK(!apps_jvm_should_start("yes"));
    unavailable = SYS_seccomp;
    CHECK(!apps_jvm_should_start("yes"));
    unavailable = -1;
    CHECK(apps_jvm_should_start("yes"));
#else
    CHECK(!apps_jvm_should_start("yes"));
#endif
}

static void presence(void) {
    struct pid_stat root = {.pid = 8, .comm_orig = string_strdupz("java"), .comm_collected = true,
                            .starttime = 10, .updated = true};
    apps_jvm_scan_begin();
    apps_jvm_submit();
    CHECK(!supervisor);
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&root);
    apps_jvm_submit();
    CHECK(staged.excluded == 1 && !supervisor);
    root.uid = 1001;
    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&root);
    apps_jvm_submit();
    CHECK(!apps_jvm_enabled && !supervisor && !staged.scan.count && !staged.scan.revision);
    publisher_available = true;
    apps_jvm_enabled = true;
    string_freez(root.comm_orig);

    JVM_SCAN scan = {.boot_us = USEC_PER_SEC, .state = JVM_SCAN_PARTIAL, .count = 1};
    update_presence(&scan, scan.boot_us);
    CHECK(!idle);
    scan.count = 0;
    scan.state = JVM_SCAN_COMPLETE;
    update_presence(&scan, scan.boot_us);
    scan.boot_us += 29 * USEC_PER_SEC;
    update_presence(&scan, scan.boot_us);
    CHECK(!idle);
    scan.boot_us += USEC_PER_SEC;
    scan.state = JVM_SCAN_PARTIAL;
    update_presence(&scan, scan.boot_us);
    CHECK(!idle);
    scan.state = JVM_SCAN_COMPLETE;
    update_presence(&scan, scan.boot_us + 2 * USEC_PER_SEC);
    CHECK(!idle);
    scan.deferred = 1;
    update_presence(&scan, scan.boot_us);
    scan.deferred = 0;
    update_presence(&scan, scan.boot_us);
    CHECK(!idle);
    scan.boot_us += 30 * USEC_PER_SEC;
    update_presence(&scan, scan.boot_us);
    CHECK(idle);
    scan.count = 1;
    update_presence(&scan, scan.boot_us);
    CHECK(!idle);
}

int main(void) {
    netdata_configured_host_prefix = "";
    activation();
    apps_jvm_enabled = true;
    presence();
    exited_candidates();
    vanished_pid();
    launch_names();
    launch_owner();
    struct pid_stat candidate = {.comm_orig = string_strdupz("java"), .comm_collected = true,
                                 .updated = true, .uid = 1001, .starttime = 100};
    struct pid_stat empty = {.comm_collected = true, .updated = true};
    JVM_DISCOVERY out;
    for (unsigned scan = 0; scan < 4; scan++) {
        apps_jvm_scan_begin();
        for (unsigned i = 2 * JVM_CACHE_MAX; i > 0; i--) {
            candidate.pid = (pid_t)i;
            apps_jvm_scan_pid(&candidate);
        }
        // The failure is learned at the end of enumeration, after ranking the next window.
        if (scan == 1 || scan == 2)
            apps_jvm_scan_missed();
        apps_jvm_scan_roles();
        apps_jvm_submit();
        CHECK(jvm_supervisor_view(supervisor, &out));
        CHECK(out.view.count == JVM_CACHE_MAX && out.view.capacity_loss == JVM_CACHE_MAX);
        CHECK(!out.view.membership_complete);
        for (size_t i = 0; i < out.view.count; i++) {
            CHECK(out.view.rows[i].confirmed);
            CHECK((out.view.rows[i].owner.pid > JVM_CACHE_MAX) == (scan == 3));
        }
    }

    apps_jvm_scan_begin();
    apps_jvm_scan_pid(&empty);
    apps_jvm_scan_roles();
    apps_jvm_submit();
    CHECK(jvm_supervisor_view(supervisor, &out));
    CHECK(out.view.membership_complete && out.view.count == 0);
    apps_jvm_stop();
    string_freez(candidate.comm_orig);
    puts("JVM discovery tests passed");
    return 0;
}
