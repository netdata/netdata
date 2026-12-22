// SPDX-License-Identifier: GPL-3.0-or-later
#include "../apps_plugin.h"
#include "discovery.h"
#include "supervisor.h"
#include "identity.h"
#include "publisher.h"

#include <limits.h>
#include <linux/seccomp.h>
#include <signal.h>
#include <sys/syscall.h>

#if (defined(__x86_64__) || defined(__aarch64__)) && !defined(__ILP32__) && defined(SYS_close_range) && \
    defined(SYS_execveat) && defined(SYS_seccomp) && defined(SECCOMP_GET_ACTION_AVAIL) && defined(SECCOMP_RET_KILL_PROCESS)
#define JVM_PLATFORM_SUPPORTED
#endif

#ifdef NETDATA_JVM_TEST_OBSERVER
void apps_jvm_test_observe(JVM_SUPERVISOR *);
#endif

bool apps_jvm_enabled;

// Check permanent platform requirements once. A missing or mismatched helper can recover after repair.
bool apps_jvm_should_start(const char *setting) {
    if (!setting || strcmp(setting, "yes") || (netdata_configured_host_prefix && *netdata_configured_host_prefix))
        return false;

#ifdef JVM_PLATFORM_SUPPORTED
    // UINT_MAX is outside the descriptor range. Neither probe changes the calling process.
    uint32_t action = SECCOMP_RET_KILL_PROCESS;
    return syscall(SYS_close_range, UINT_MAX, UINT_MAX, 0) == 0 &&
           syscall(SYS_seccomp, SECCOMP_GET_ACTION_AVAIL, 0, &action) == 0;
#else
    return false;
#endif
}

// The process collector is the only writer. Nothing here retains a pointer across a scan.
static JVM_SUPERVISOR *supervisor;
static JVM_INVENTORY staged;
static uint64_t revision, cursor;
static JVM_OWNER prior[JVM_CACHE_MAX], confirmed[JVM_CACHE_MAX];
static size_t prior_count, confirmed_count;

// Keep host diagnostics through short restarts. Only fresh, complete inventories prove absence.
#define JVM_IDLE_GRACE_US (30ULL * USEC_PER_SEC)
static uint64_t empty_since;
static bool idle = true;

static void update_presence(const JVM_SCAN *scan, uint64_t now) {
    if (scan->count || scan->deferred) {
        empty_since = 0;
        idle = false;
    }
    else if (!idle && scan->state == JVM_SCAN_COMPLETE && !scan->omitted &&
             now >= scan->boot_us && now - scan->boot_us <= jvm_lifetime_us((uint64_t)update_every * USEC_PER_SEC)) {
        if (!empty_since)
            empty_since = scan->boot_us;
        else if (scan->boot_us >= empty_since + JVM_IDLE_GRACE_US)
            idle = true;
    }
}

void apps_jvm_stop(void) {
    jvm_publisher_stop();
    jvm_supervisor_stop(supervisor);
    supervisor = NULL;
}

void apps_jvm_scan_begin(void) {
    if (!apps_jvm_enabled)
        return;
    JVM_TIME now;
    memset(&staged, 0, sizeof(staged));
    confirmed_count = 0;
    if (jvm_time_now(&now)) {
        staged.scan = (JVM_SCAN){.revision = ++revision, .boot_us = now.boot_us, .state = JVM_SCAN_COMPLETE};
        jvm_publisher_scanning(revision);
    }
}

void apps_jvm_scan_missed(void) {
    if (staged.scan.revision) {
        staged.scan.state = JVM_SCAN_PARTIAL;
        staged.scan.omitted++;
    }
}

static void confirm_launch_name(struct pid_stat *p) {
    if (!p || !p->jvm_name)
        return;

    // The command is read before stat and status have finished updating the owner.
    bool same_owner = p->jvm_last_birth == p->starttime && p->jvm_last_uid == p->uid;
    bool java = p->comm_collected && !strcmp(string2str(p->comm_orig), "java");
    bool valid = p->jvm_name_pending ? staged.scan.revision && p->updated && p->uid : same_owner;
    if (!java || !valid) {
        string_freez(p->jvm_name);
        p->jvm_name = NULL;
    }
    p->jvm_name_pending = false;
}

static uint64_t rotation_order(uint64_t pid) {
    return pid > cursor ? pid : pid + (UINT64_C(1) << 32);
}

static void stage_candidate(JVM_OWNER owner) {
    // Completeness is known only after enumeration. Remember incumbent sightings even
    // when the next rotation window excludes them. Duplicate sightings cannot overflow.
    for (size_t j = 0; j < prior_count; j++) {
        if (jvm_same_owner(owner, prior[j])) {
            confirmed[confirmed_count++] = owner;
            prior[j] = prior[--prior_count];
            break;
        }
    }

    // Keep the first bounded window after the cursor, independent of procfs directory order.
    size_t i = staged.scan.count;
    if (i == JVM_CACHE_MAX) {
        staged.scan.deferred++;
        if (rotation_order(owner.pid) >= rotation_order(staged.owners[i - 1].pid))
            return;
        i--;
    }
    else
        staged.scan.count++;
    while (i && rotation_order(staged.owners[i - 1].pid) > rotation_order(owner.pid)) {
        staged.owners[i] = staged.owners[i - 1];
        i--;
    }
    staged.owners[i] = owner;
}

void apps_jvm_scan_pid(struct pid_stat *p) {
    confirm_launch_name(p);
    if (!staged.scan.revision)
        return;
    if (!p || !p->updated || !p->comm_collected) {
        // A failed stat or status read can race with exit. Collection may have cleared errno.
        if (p && !p->updated && p->pid > 0 && kill(p->pid, 0) == -1 && errno == ESRCH)
            return;
        apps_jvm_scan_missed();
        return;
    }
    // An exited process stays in procfs until its parent reaps it.
    if (p->state == 'Z' || p->state == 'X' || strcmp(string2str(p->comm_orig), "java"))
        return;
    if (!p->uid) {
        staged.excluded++;
        return;
    }

    JVM_OWNER owner = {(uint64_t)p->pid, p->starttime, p->uid};
    if (!jvm_owner_valid(owner)) {
        apps_jvm_scan_missed();
        return;
    }
    if (p->jvm_last_scan + 1 != revision || p->jvm_last_birth != owner.start_ticks || p->jvm_last_uid != owner.uid)
        p->jvm_sightings = 0;
    p->jvm_last_scan = revision;
    p->jvm_last_birth = owner.start_ticks;
    p->jvm_last_uid = owner.uid;
    if (p->jvm_sightings < JVM_PROCESS_SIGHTINGS)
        p->jvm_sightings++;

    stage_candidate(owner);
}

void apps_jvm_scan_roles(void) {
    if (staged.scan.state == JVM_SCAN_PARTIAL && staged.scan.deferred) {
        // A partial scan cannot evict incumbents. Give slots to all seen incumbents first.
        for (size_t i = 0; i < staged.scan.count && confirmed_count < JVM_CACHE_MAX; i++) {
            size_t j = 0;
            while (j < confirmed_count && confirmed[j].pid != staged.owners[i].pid)
                j++;
            if (j == confirmed_count)
                confirmed[confirmed_count++] = staged.owners[i];
        }
        memcpy(staged.owners, confirmed, confirmed_count * sizeof(*confirmed));
        staged.scan.count = confirmed_count;
    }
    for (size_t i = 0; i < staged.scan.count; i++) {
        struct pid_stat *p = find_pid_entry((pid_t)staged.owners[i].pid);
        if (!p || !p->updated || p->starttime != staged.owners[i].start_ticks || p->uid != staged.owners[i].uid)
            continue;
        jvm_role(p, &staged.roles[i]);
    }
}

void apps_jvm_submit(void) {
    if (!apps_jvm_enabled || !staged.scan.revision)
        return;
    if (!supervisor) {
        if (!staged.scan.count)
            return;
        supervisor = jvm_supervisor_start((uint64_t)update_every * USEC_PER_SEC);
        if (!supervisor || !jvm_publisher_start(supervisor)) {
            netdata_log_error("Cannot start the JVM %s. JVM collection is disabled until apps.plugin restarts.",
                              supervisor ? "publisher" : "supervisor");
            jvm_supervisor_stop(supervisor);
            supervisor = NULL;
            staged = (JVM_INVENTORY){0};
            apps_jvm_enabled = false;
            return;
        }
    }

    JVM_TIME now;
    update_presence(&staged.scan, jvm_time_now(&now) ? now.boot_us : 0);
    staged.idle = idle;
#ifdef NETDATA_JVM_TEST_OBSERVER
    apps_jvm_test_observe(supervisor);
#endif
    if (jvm_supervisor_submit(supervisor, &staged) && staged.scan.state == JVM_SCAN_COMPLETE)
        cursor = staged.scan.deferred ? staged.owners[staged.scan.count - 1].pid : 0;
    static JVM_DISCOVERY latest;
    prior_count = 0;
    if (jvm_supervisor_view(supervisor, &latest)) {
        prior_count = latest.view.count;
        for (size_t i = 0; i < prior_count; i++)
            prior[i] = latest.view.rows[i].owner;
    }
    staged.scan.revision = 0;
}
