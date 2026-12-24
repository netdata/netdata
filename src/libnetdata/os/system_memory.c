// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/libnetdata.h"

// ----------------------------------------------------------------------------
// platform readers - called only by the bootstrap read and the sampler thread,
// never concurrently, so the readers may keep private state

// Windows
#if defined(OS_WINDOWS)
#include <windows.h>

static OS_SYSTEM_MEMORY system_memory_read(bool query_total_ram __maybe_unused) {
    OS_SYSTEM_MEMORY sm = OS_SYSTEM_MEMORY_EMPTY;

    MEMORYSTATUSEX statex;
    statex.dwLength = sizeof(statex);
    if (GlobalMemoryStatusEx(&statex)) {
        sm.ram_total_bytes = statex.ullTotalPhys;
        sm.ram_available_bytes = statex.ullAvailPhys;
    }

    return sm;
}
#endif

// Linux
#if defined(OS_LINUX)

// ----------------------------------------------------------------------------------------------
// Resolving OUR cgroup, not the root of the hierarchy.
//
// Reading /sys/fs/cgroup/memory.max only gives our limit when the cgroup is namespaced - which is
// what container runtimes do, so our own cgroup appears as "/". Without a namespace (netdata run
// as a systemd unit with MemoryMax=, or dropped into a slice) that path is the REAL root, which can
// never carry a limit, so the limit was silently missed and we fell back to host /proc/meminfo.
//
// In cgroup v2 any ancestor can cap us, so the limit that actually binds is the smallest one along
// the chain from our own cgroup up to the root; usage is then read from that same cgroup.

// anything at or above this is the kernel's "no limit" sentinel (v2 writes "max",
// v1 writes PAGE_COUNTER_MAX)
#define CGROUP_LIMIT_UNLIMITED (1ULL << 62)

// The memory files of a cgroup version, and the reader's state for them.
typedef struct {
    const char *base;               // the mount point of the hierarchy
    const char *self_cgroup;        // /proc/self/cgroup (a fixture in the unit test)
    bool v2;                        // how to find our path in self_cgroup
    const char *limit_file;         // the memory limit, used as total RAM
    const char *usage_file;         // the memory in use
    const char *inactive_key;       // the memory.stat key of the inactive file pages, with its separator
    size_t inactive_key_len;
    char dir[4096];                 // our own cgroup, "" = not resolved
    OS_SYSTEM_MEMORY sm;            // the last sample
} CGROUP_MEMORY_READER;

#define CGROUP_INACTIVE_KEY(key) .inactive_key = (key), .inactive_key_len = sizeof(key) - 1

static CGROUP_MEMORY_READER cgroup_v1 = {
    .base = "/sys/fs/cgroup/memory",
    .self_cgroup = "/proc/self/cgroup",
    .v2 = false,
    .limit_file = "memory.limit_in_bytes",
    .usage_file = "memory.usage_in_bytes",
    CGROUP_INACTIVE_KEY("total_inactive_file "),
};

static CGROUP_MEMORY_READER cgroup_v2 = {
    .base = "/sys/fs/cgroup",
    .self_cgroup = "/proc/self/cgroup",
    .v2 = true,
    .limit_file = "memory.max",
    .usage_file = "memory.current",
    CGROUP_INACTIVE_KEY("inactive_file "),
};

// Our path inside a hierarchy, from /proc/self/cgroup.
// v2 lines look like "0::/system.slice/netdata.service"; v1 like "9:memory:/foo".
static bool cgroup_self_relative_path(const char *self_cgroup, bool v2, char *dst, size_t dst_len) {
    char buf[4096];
    if(read_txt_file(self_cgroup, buf, sizeof(buf)) != 0)
        return false;

    char *saveptr = NULL;
    for(char *line = strtok_r(buf, "\n", &saveptr); line ; line = strtok_r(NULL, "\n", &saveptr)) {
        const char *path = NULL;

        if(v2) {
            if(strncmp(line, "0::", 3) == 0)
                path = line + 3;
        }
        else {
            // find the controller field between the 1st and 2nd colon
            char *c1 = strchr(line, ':');
            if(!c1) continue;
            char *c2 = strchr(c1 + 1, ':');
            if(!c2) continue;
            *c2 = '\0';
            // the memory controller may be co-mounted, e.g. "cpu,memory"
            if(strstr(c1 + 1, "memory"))
                path = c2 + 1;
        }

        if(path) {
            if(*path != '/') return false;
            strncpyz(dst, path, dst_len - 1);
            return true;
        }
    }

    return false;
}

// a limit file's value, or 0 when it is missing, unparsable or unlimited
static uint64_t cgroup_read_limit(const char *path) {
    char buf[128];
    if(read_txt_file(path, buf, sizeof(buf)) != 0 || strncmp(buf, "max", 3) == 0)
        return 0;

    uint64_t v = str2ull(buf, NULL);
    return (v < CGROUP_LIMIT_UNLIMITED) ? v : 0;
}

// Resolve our own cgroup from self_cgroup into cg->dir.
static bool cgroup_resolve_self(CGROUP_MEMORY_READER *cg) {
    char rel[4096];
    if(!cgroup_self_relative_path(cg->self_cgroup, cg->v2, rel, sizeof(rel)))
        return false;

    snprintfz(cg->dir, sizeof(cg->dir), "%s%s", cg->base, rel);
    return true;
}

// Read one cgroup of the hierarchy. Returns false when it cannot be read; *limit is 0 when it
// has no limit, and then *available is not set.
static bool cgroup_read_level(const CGROUP_MEMORY_READER *cg, const char *dir, uint64_t *limit, uint64_t *available) {
    char buf[4096];
    char path[8192];

    snprintfz(path, sizeof(path), "%s/%s", dir, cg->limit_file);
    *limit = cgroup_read_limit(path);
    if(!*limit)
        return true;

    snprintfz(path, sizeof(path), "%s/%s", dir, cg->usage_file);
    if(read_txt_file(path, buf, sizeof(buf)) != 0)
        return false;

    const uint64_t used = str2ull(buf, NULL);
    if(!used)
        return false;

    // the page cache is optional: without it, all used memory counts as unavailable
    uint64_t inactive = 0;
    snprintfz(path, sizeof(path), "%s/memory.stat", dir);
    if(read_txt_file(path, buf, sizeof(buf)) == 0) {
        const char *s = strstr(buf, cg->inactive_key);
        if(s) {
            inactive = str2ull(s + cg->inactive_key_len, NULL);
            if(inactive > used)
                inactive = 0;
        }
    }

    // usage at or above the limit (it was just lowered, or reclaim is behind) is a valid
    // reading: what reclaiming the inactive file cache would not bring under the limit is
    // not available
    const uint64_t working_set = used - inactive;
    *available = (working_set >= *limit) ? 0 : *limit - working_set;
    return true;
}

// Every limit from our cgroup up to the root binds us: total RAM is the tightest limit, and the
// available memory is the least room left under any of them - a parent with a larger limit can
// still have less room, when its other children use it.
// Our cgroup is resolved again when query_total_ram is set (source re-detection); in between,
// the limits are re-read on every sample, so a changed limit is followed at once. When no
// limit is left, the read fails and detection runs again on the next one.
static OS_SYSTEM_MEMORY os_system_memory_cgroup(CGROUP_MEMORY_READER *cg, bool query_total_ram) {
    char dir[sizeof(cg->dir)];
    uint64_t total = UINT64_MAX, available = UINT64_MAX;
    const size_t base_len = strlen(cg->base);

    if((query_total_ram || !cg->dir[0]) && !cgroup_resolve_self(cg))
        goto failed;

    strncpyz(dir, cg->dir, sizeof(dir) - 1);
    for(;;) {
        uint64_t limit, avail = 0;
        if(!cgroup_read_level(cg, dir, &limit, &avail))
            goto failed;

        if(limit) {
            if(limit < total) total = limit;
            if(avail < available) available = avail;
        }

        if(strlen(dir) <= base_len) break;      // just did the root - done

        char *slash = strrchr(dir + base_len, '/');
        if(!slash) break;
        *slash = '\0';                          // ascend one level (base == the root)
    }

    if(total == UINT64_MAX)
        goto failed;

    cg->sm.ram_total_bytes = total;
    cg->sm.ram_available_bytes = (available > total) ? total : available;
    return cg->sm;

failed:
    cg->dir[0] = '\0';
    cg->sm = OS_SYSTEM_MEMORY_EMPTY;
    return cg->sm;
}

#define MEMINFO_MEMTOTAL "MemTotal:"
#define MEMINFO_MEMAVAILABLE "MemAvailable:"

static OS_SYSTEM_MEMORY os_system_memory_meminfo(void) {
    OS_SYSTEM_MEMORY sm;

    char buf[4096];
    if (read_txt_file("/proc/meminfo", buf, sizeof(buf)) != 0)
        return OS_SYSTEM_MEMORY_EMPTY;

    char *s = strstr(buf, MEMINFO_MEMTOTAL);
    if(!s) return OS_SYSTEM_MEMORY_EMPTY;
    s += sizeof(MEMINFO_MEMTOTAL) - 1;
    while(isspace((uint8_t)*s)) s++;
    sm.ram_total_bytes = str2ull(s, NULL) * 1024;

    s = strstr(buf, MEMINFO_MEMAVAILABLE);
    if(!s) return OS_SYSTEM_MEMORY_EMPTY;
    s += sizeof(MEMINFO_MEMAVAILABLE) - 1;
    while(isspace((uint8_t)*s)) s++;
    sm.ram_available_bytes = str2ull(s, NULL) * 1024;

    return sm;
}

typedef enum {
    OS_MEM_SRC_UNKNOWN,
    OS_MEM_SRC_CGROUP_V1,
    OS_MEM_SRC_CGROUP_V2,
    OS_MEM_SRC_MEMINFO,
} OS_MEM_SRC;

// a cgroup is used only when it reports less memory than the whole system;
// a cgroup at its limit reports nothing available, and it still binds us
static bool cgroup_is_within_meminfo(OS_SYSTEM_MEMORY cg, OS_SYSTEM_MEMORY mi) {
    return cg.ram_total_bytes &&
           cg.ram_total_bytes <= mi.ram_total_bytes && cg.ram_available_bytes < mi.ram_available_bytes;
}

// query_total_ram also re-detects the source (meminfo, cgroup v1 or v2)
static OS_SYSTEM_MEMORY system_memory_read(bool query_total_ram) {
    static OS_MEM_SRC src = OS_MEM_SRC_UNKNOWN;
    OS_SYSTEM_MEMORY sm;

    if(query_total_ram)
        // let it auto-detect
        src = OS_MEM_SRC_UNKNOWN;

    switch(src) {
        case OS_MEM_SRC_MEMINFO:
            sm = os_system_memory_meminfo();
            break;

        case OS_MEM_SRC_CGROUP_V2:
            sm = os_system_memory_cgroup(&cgroup_v2, query_total_ram);
            if(OS_SYSTEM_MEMORY_OK(sm))
                break;
            // the cgroup no longer limits us (its limit was removed): detect the source again now,
            // instead of leaving the published sample to age until the next read
            goto detect;

        case OS_MEM_SRC_CGROUP_V1:
            sm = os_system_memory_cgroup(&cgroup_v1, query_total_ram);
            if(OS_SYSTEM_MEMORY_OK(sm))
                break;
            goto detect;

        default:
        case OS_MEM_SRC_UNKNOWN:
        detect: {
            OS_SYSTEM_MEMORY mi = os_system_memory_meminfo();
            OS_SYSTEM_MEMORY v1 = os_system_memory_cgroup(&cgroup_v1, true);
            OS_SYSTEM_MEMORY v2 = os_system_memory_cgroup(&cgroup_v2, true);

            if(cgroup_is_within_meminfo(v2, mi)) {
                sm = v2;
                src = OS_MEM_SRC_CGROUP_V2;
            }
            else if(cgroup_is_within_meminfo(v1, mi)) {
                sm = v1;
                src = OS_MEM_SRC_CGROUP_V1;
            }
            else {
                sm = mi;
                src = OS_MEM_SRC_MEMINFO;
            }
        }
    }

    if(!OS_SYSTEM_MEMORY_OK(sm))
        // the source failed - detect it again on the next read
        src = OS_MEM_SRC_UNKNOWN;

    return sm;
}
#endif

// FreeBSD
#if defined(OS_FREEBSD)
#include <sys/types.h>
#include <sys/sysctl.h>

static OS_SYSTEM_MEMORY system_memory_read(bool query_total_ram) {
    static OS_SYSTEM_MEMORY sm = OS_SYSTEM_MEMORY_EMPTY;

    // Query the total RAM only if needed or if it hasn't been cached
    if (query_total_ram || sm.ram_total_bytes == 0) {
        uint64_t total_pages = 0;
        size_t size = sizeof(total_pages);
        if (sysctlbyname("vm.stats.vm.v_page_count", &total_pages, &size, NULL, 0) != 0)
            goto failed;

        unsigned long page_size = 0;
        size = sizeof(page_size);
        if (sysctlbyname("hw.pagesize", &page_size, &size, NULL, 0) != 0)
            goto failed;

        sm.ram_total_bytes = total_pages * page_size;
    }

    // Query the available RAM (free + inactive pages)
    uint64_t free_pages = 0, inactive_pages = 0;
    size_t size = sizeof(free_pages);
    if (sysctlbyname("vm.stats.vm.v_free_count", &free_pages, &size, NULL, 0) != 0 ||
        sysctlbyname("vm.stats.vm.v_inactive_count", &inactive_pages, &size, NULL, 0) != 0)
        goto failed;

    unsigned long page_size = 0;
    size = sizeof(page_size);
    if (sysctlbyname("hw.pagesize", &page_size, &size, NULL, 0) != 0)
        goto failed;

    sm.ram_available_bytes = (free_pages + inactive_pages) * page_size;

    return sm;

failed:
    sm = OS_SYSTEM_MEMORY_EMPTY;
    return sm;
}
#endif

// macOS
#if defined(OS_MACOS)
#include <mach/mach.h>
#include <sys/sysctl.h>

static OS_SYSTEM_MEMORY system_memory_read(bool query_total_ram) {
    static uint64_t total_ram = 0;
    static uint64_t page_size = 0;

    if (page_size == 0) {
        size_t len = sizeof(page_size);
        if (sysctlbyname("hw.pagesize", &page_size, &len, NULL, 0) != 0)
            return OS_SYSTEM_MEMORY_EMPTY;
    }

    if (query_total_ram || total_ram == 0) {
        size_t len = sizeof(total_ram);
        if (sysctlbyname("hw.memsize", &total_ram, &len, NULL, 0) != 0)
            return OS_SYSTEM_MEMORY_EMPTY;
    }

    uint64_t ram_available = 0;
    if (page_size > 0) {
        vm_statistics64_data_t vm_info;
        mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
        mach_port_t mach_port = mach_host_self();

        if (host_statistics64(mach_port, HOST_VM_INFO64, (host_info_t)&vm_info, &count) != KERN_SUCCESS) {
            mach_port_deallocate(mach_task_self(), mach_port);
            return OS_SYSTEM_MEMORY_EMPTY;
        }

        ram_available = (vm_info.free_count + vm_info.inactive_count + vm_info.purgeable_count) * page_size;
        mach_port_deallocate(mach_task_self(), mach_port);
    }

    return (OS_SYSTEM_MEMORY){
        .ram_total_bytes = total_ram,
        .ram_available_bytes = ram_available,
    };
}
#endif

// ----------------------------------------------------------------------------
// the published sample

#define SYSTEM_MEMORY_SAMPLE_EVERY_MS 1000
#define SYSTEM_MEMORY_REDETECT_EVERY_UT (60 * USEC_PER_SEC)

// A seqlock with a single writer (the bootstrap read, then the sampler - never both at once):
// seq is odd while a sample is being written, so a reader never mixes the fields of two samples.
static struct {
    uint32_t seq;
    uint64_t ram_total_bytes;
    uint64_t ram_available_bytes;
    usec_t sampled_ut;              // monotonic time of the last valid sample, 0 = none yet
} published = { 0 };

// only valid samples are published: a failed read keeps the previous sample, and lets it age
static void system_memory_publish(OS_SYSTEM_MEMORY sm) {
    if(!OS_SYSTEM_MEMORY_OK(sm))
        return;

    usec_t now_ut = now_monotonic_usec();   // outside the write window, to keep it short

    uint32_t seq = __atomic_load_n(&published.seq, __ATOMIC_RELAXED);
    __atomic_store_n(&published.seq, seq + 1, __ATOMIC_RELAXED);
    __atomic_thread_fence(__ATOMIC_RELEASE);

    __atomic_store_n(&published.ram_total_bytes, sm.ram_total_bytes, __ATOMIC_RELAXED);
    __atomic_store_n(&published.ram_available_bytes, sm.ram_available_bytes, __ATOMIC_RELAXED);
    __atomic_store_n(&published.sampled_ut, now_ut, __ATOMIC_RELAXED);

    __atomic_store_n(&published.seq, seq + 2, __ATOMIC_RELEASE);
}

OS_SYSTEM_MEMORY os_system_memory_cached(usec_t max_age_ut) {
    return os_system_memory_cached_at(max_age_ut, NULL);
}

OS_SYSTEM_MEMORY os_system_memory_cached_at(usec_t max_age_ut, usec_t *sampled_at_ut) {
    OS_SYSTEM_MEMORY sm;
    usec_t sampled_ut;

    if(sampled_at_ut)
        *sampled_at_ut = 0;

    // the writer does three stores and no I/O, so a retry is rare; still bounded, since this runs on fatal paths
    for(size_t tries = 0; ; tries++) {
        if(tries >= 1000)
            return OS_SYSTEM_MEMORY_EMPTY;

        uint32_t seq = __atomic_load_n(&published.seq, __ATOMIC_ACQUIRE);
        if(seq & 1) {
            yield_the_processor();
            continue;
        }

        sm.ram_total_bytes = __atomic_load_n(&published.ram_total_bytes, __ATOMIC_RELAXED);
        sm.ram_available_bytes = __atomic_load_n(&published.ram_available_bytes, __ATOMIC_RELAXED);
        sampled_ut = __atomic_load_n(&published.sampled_ut, __ATOMIC_RELAXED);

        __atomic_thread_fence(__ATOMIC_ACQUIRE);
        if(__atomic_load_n(&published.seq, __ATOMIC_RELAXED) == seq)
            break;
    }

    if(!sampled_ut)
        return OS_SYSTEM_MEMORY_EMPTY;

    if(max_age_ut && now_monotonic_usec() > sampled_ut + max_age_ut)
        return OS_SYSTEM_MEMORY_EMPTY;

    if(sampled_at_ut)
        *sampled_at_ut = sampled_ut;

    return sm;
}

// ----------------------------------------------------------------------------
// the first read, before the sampler runs

typedef enum {
    SYSTEM_MEMORY_BOOTSTRAP_NONE = 0,
    SYSTEM_MEMORY_BOOTSTRAP_RUNNING,
    SYSTEM_MEMORY_BOOTSTRAP_DONE,
} SYSTEM_MEMORY_BOOTSTRAP;

static SYSTEM_MEMORY_BOOTSTRAP bootstrap_state = SYSTEM_MEMORY_BOOTSTRAP_NONE;

// One read, once per process, even if it fails: after it, only the sampler reads.
// Concurrent callers sleep (not spin) until it finishes, which may take as long as the read blocks.
static void system_memory_bootstrap(void) {
    if(__atomic_load_n(&bootstrap_state, __ATOMIC_ACQUIRE) == SYSTEM_MEMORY_BOOTSTRAP_DONE)
        return;

    SYSTEM_MEMORY_BOOTSTRAP expected = SYSTEM_MEMORY_BOOTSTRAP_NONE;
    if(__atomic_compare_exchange_n(&bootstrap_state, &expected, SYSTEM_MEMORY_BOOTSTRAP_RUNNING,
                                   false, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
        system_memory_publish(system_memory_read(true));
        __atomic_store_n(&bootstrap_state, SYSTEM_MEMORY_BOOTSTRAP_DONE, __ATOMIC_RELEASE);
        return;
    }

    while(__atomic_load_n(&bootstrap_state, __ATOMIC_ACQUIRE) != SYSTEM_MEMORY_BOOTSTRAP_DONE)
        sleep_usec(USEC_PER_MS);
}

OS_SYSTEM_MEMORY os_system_memory(void) {
    system_memory_bootstrap();
    return os_system_memory_cached(0);
}

// ----------------------------------------------------------------------------
// the sampler thread

static struct {
    ND_THREAD *thread;
    struct completion wake;         // shortens the sleep when the thread is asked to stop
    bool exited;
    bool join_failed;               // the handle was given up without a clean join
} sampler = { 0 };

static void system_memory_sampler_cancel(void *data __maybe_unused) {
    completion_mark_complete_a_job(&sampler.wake);
}

static void system_memory_sampler_thread(void *ptr __maybe_unused) {
    worker_register("SYSMEM");
    worker_register_job_name(0, "read");
    nd_thread_register_canceller(system_memory_sampler_cancel, NULL);

    usec_t last_redetect_ut = now_monotonic_usec();
    unsigned job_id = 0;

    while(!nd_thread_signaled_to_cancel()) {
        worker_is_idle();
        job_id = completion_wait_for_a_job_with_timeout(&sampler.wake, job_id, SYSTEM_MEMORY_SAMPLE_EVERY_MS);

        if(nd_thread_signaled_to_cancel())
            break;

        worker_is_busy(0);

        usec_t now_ut = now_monotonic_usec();
        bool redetect = now_ut - last_redetect_ut >= SYSTEM_MEMORY_REDETECT_EVERY_UT;
        if(redetect)
            last_redetect_ut = now_ut;

        system_memory_publish(system_memory_read(redetect));
    }

    worker_unregister();
    __atomic_store_n(&sampler.exited, true, __ATOMIC_RELEASE);
}

void os_system_memory_sampler_start(void) {
    FUNCTION_RUN_ONCE();

    // the sampler must be the only reader: finish the first read before it starts
    system_memory_bootstrap();

    completion_init(&sampler.wake);
    sampler.thread = nd_thread_create("SYSMEM", NETDATA_THREAD_OPTION_MANUAL_JOIN, system_memory_sampler_thread, NULL);
    if(!sampler.thread)
        completion_destroy(&sampler.wake);
}

bool os_system_memory_sampler_stop(usec_t timeout_ut) {
    if(!sampler.thread)
        return !sampler.join_failed;

    if(nd_thread_is_me(sampler.thread))
        // a fatal on the sampler itself - it cannot wait for itself
        return false;

    nd_thread_signal_cancel(sampler.thread);

    usec_t until_ut = now_monotonic_usec() + timeout_ut;
    while(!__atomic_load_n(&sampler.exited, __ATOMIC_ACQUIRE)) {
        if(now_monotonic_usec() >= until_ut)
            // stuck in a read: abandon it
            return false;

        sleep_usec(10 * USEC_PER_MS);
    }

    if(nd_thread_join(sampler.thread) != 0) {
        // the join may have freed the handle anyway: never touch it again, and leave the thread behind
        sampler.thread = NULL;
        sampler.join_failed = true;
        return false;
    }

    sampler.thread = NULL;
    completion_destroy(&sampler.wake);
    return true;
}

// ----------------------------------------------------------------------------

double os_system_memory_available_percent(OS_SYSTEM_MEMORY mem) {
    if (!OS_SYSTEM_MEMORY_OK(mem))
        return 100.0;

    return 100.0 * (double)mem.ram_available_bytes / (double)mem.ram_total_bytes;
}

// ----------------------------------------------------------------------------
// unit test

static bool sm_equal(OS_SYSTEM_MEMORY a, OS_SYSTEM_MEMORY b) {
    return a.ram_total_bytes == b.ram_total_bytes && a.ram_available_bytes == b.ram_available_bytes;
}

#define SM_CHECK(cond, msg) do {                                        \
    if(!(cond)) { fprintf(stderr, "SYSTEM MEMORY: FAILED: %s\n", msg); errors++; } \
} while(0)

static bool sm_unittest_writer_stop = false;
static bool sm_unittest_writer_started = false;

// publishes samples whose two fields are always equal; a reader seeing them differ got a mixed sample
static void sm_unittest_writer(void *ptr __maybe_unused) {
    for(uint64_t v = 1; !__atomic_load_n(&sm_unittest_writer_stop, __ATOMIC_RELAXED); v++) {
        system_memory_publish((OS_SYSTEM_MEMORY){ .ram_total_bytes = v, .ram_available_bytes = v });
        if(v == 1)
            __atomic_store_n(&sm_unittest_writer_started, true, __ATOMIC_RELEASE);
    }
}

#if defined(OS_LINUX)
// writes a fixture file, or removes it when content is NULL
static bool sm_fixture_set(const char *path, const char *content) {
    if(!content)
        return unlink(path) == 0 || errno == ENOENT;

    FILE *fp = fopen(path, "w");
    if(!fp)
        return false;

    bool ok = fputs(content, fp) >= 0;
    return fclose(fp) == 0 && ok;
}

// writes a file of the reader's cgroup (cg->dir), or removes it when content is NULL
static bool sm_fixture_set_file(const CGROUP_MEMORY_READER *cg, const char *file, const char *content) {
    char path[FILENAME_MAX + 1];
    snprintfz(path, sizeof(path), "%s/%s", cg->dir, file);
    return sm_fixture_set(path, content);
}

static bool sm_fixture_set_all(const CGROUP_MEMORY_READER *cg, const char *limit, const char *usage, const char *stat) {
    return sm_fixture_set_file(cg, cg->limit_file, limit) &&
           sm_fixture_set_file(cg, cg->usage_file, usage) &&
           sm_fixture_set_file(cg, "memory.stat", stat);
}

// a production reader pointed at a fixture hierarchy, so its file names and memory.stat key are the ones
// under test; dir is set to the fixture root, which is where a self_cgroup of "/" resolves
static CGROUP_MEMORY_READER sm_fixture_reader(const CGROUP_MEMORY_READER *production, const char *base, const char *self_cgroup) {
    CGROUP_MEMORY_READER cg = *production;
    cg.base = base;
    cg.self_cgroup = self_cgroup;
    strncpyz(cg.dir, base, sizeof(cg.dir) - 1);
    cg.sm = OS_SYSTEM_MEMORY_EMPTY;
    return cg;
}

// the cgroup reader on fixture files: values, failures, and the cached total
static int sm_cgroup_reader_unittest(void) {
    int errors = 0;

    char dir[] = "/tmp/netdata-sysmem-XXXXXX";
    if(!mkdtemp(dir)) {
        fprintf(stderr, "SYSTEM MEMORY: FAILED: cannot create a fixture directory\n");
        return 1;
    }

    // our cgroup is the root of the fixture hierarchy: "0::/" for v2, "4:memory:/" for v1
    char self_v1[FILENAME_MAX + 1], self_v2[FILENAME_MAX + 1];
    snprintfz(self_v1, sizeof(self_v1), "%s/self-v1", dir);
    snprintfz(self_v2, sizeof(self_v2), "%s/self-v2", dir);
    if(!sm_fixture_set(self_v1, "12:cpu,cpuacct:/\n4:memory:/\n") || !sm_fixture_set(self_v2, "0::/\n")) {
        fprintf(stderr, "SYSTEM MEMORY: FAILED: cannot write the self cgroup fixtures\n");
        errors++;
    }

    const CGROUP_MEMORY_READER v1 = sm_fixture_reader(&cgroup_v1, dir, self_v1);
    const CGROUP_MEMORY_READER v2 = sm_fixture_reader(&cgroup_v2, dir, self_v2);

    // every case starts from a fresh reader and queries the total
    const struct {
        const char *name;
        const CGROUP_MEMORY_READER *reader;
        const char *limit, *usage, *stat;      // NULL = the file is missing
        OS_SYSTEM_MEMORY expected;
    } cases[] = {
        { "v2 subtracts the inactive page cache from used",
          &v2, "1000\n", "600\n", "anon 400\ninactive_file 100\nactive_file 100\n", { 1000, 500 } },
        { "v2 values above 4 GiB",
          &v2, "8589934592\n", "4294967296\n", "inactive_file 1073741824\n", { 8589934592ULL, 5368709120ULL } },
        { "v1 uses total_inactive_file, not inactive_file",
          &v1, "1000\n", "600\n", "inactive_file 50\ntotal_inactive_file 100\n", { 1000, 500 } },
        { "v1 without total_inactive_file counts all used memory",
          &v1, "1000\n", "600\n", "inactive_file 50\n", { 1000, 400 } },
        { "a missing memory.stat counts all used memory",
          &v2, "1000\n", "600\n", NULL, { 1000, 400 } },
        { "inactive above used is ignored",
          &v2, "1000\n", "600\n", "inactive_file 700\n", { 1000, 400 } },
        { "inactive 0",
          &v2, "1000\n", "600\n", "inactive_file 0\n", { 1000, 400 } },
        { "used equal to the limit leaves nothing available",
          &v2, "1000\n", "1000\n", "anon 1000\n", { 1000, 0 } },
        { "an unlimited cgroup v2 fails",
          &v2, "max\n", "600\n", "inactive_file 100\n", { 0, 0 } },
        { "a zero limit fails",
          &v2, "0\n", "600\n", "inactive_file 100\n", { 0, 0 } },
        { "a missing limit fails",
          &v2, NULL, "600\n", "inactive_file 100\n", { 0, 0 } },
        { "a missing usage fails",
          &v2, "1000\n", NULL, "inactive_file 100\n", { 0, 0 } },
        { "zero usage fails",
          &v2, "1000\n", "0\n", "inactive_file 100\n", { 0, 0 } },
        { "usage above the limit: only the page cache that brings it under the limit is available",
          &v2, "1000\n", "1001\n", "inactive_file 100\n", { 1000, 99 } },
        { "usage above the limit by more than the page cache leaves nothing available",
          &v2, "1000\n", "1500\n", "inactive_file 100\n", { 1000, 0 } },
    };

    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        CGROUP_MEMORY_READER cg = *cases[i].reader;
        if(!sm_fixture_set_all(&cg, cases[i].limit, cases[i].usage, cases[i].stat)) {
            fprintf(stderr, "SYSTEM MEMORY: FAILED: cannot write the fixture of '%s'\n", cases[i].name);
            errors++;
            continue;
        }

        OS_SYSTEM_MEMORY sm = os_system_memory_cgroup(&cg, true);
        if(!sm_equal(sm, cases[i].expected)) {
            fprintf(stderr, "SYSTEM MEMORY: FAILED: %s: got total %" PRIu64 " available %" PRIu64
                            ", expected total %" PRIu64 " available %" PRIu64 "\n",
                    cases[i].name, sm.ram_total_bytes, sm.ram_available_bytes,
                    cases[i].expected.ram_total_bytes, cases[i].expected.ram_available_bytes);
            errors++;
        }
    }

    // the limit is read on every sample, and a failed read drops the resolved cgroup
    {
        CGROUP_MEMORY_READER cg = v2;
        bool ok = sm_fixture_set_all(&cg, "1000\n", "600\n", NULL);
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, true), (OS_SYSTEM_MEMORY){ 1000, 400 }),
                 "the first read queries the limit");

        ok = sm_fixture_set_file(&cg, cg.limit_file, "2000\n");
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, false), (OS_SYSTEM_MEMORY){ 2000, 1400 }),
                 "a changed limit is followed without re-detection");

        ok = sm_fixture_set_file(&cg, cg.limit_file, "max\n");
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, false), OS_SYSTEM_MEMORY_EMPTY),
                 "a removed limit fails the read");
        SM_CHECK(!cg.dir[0], "a failed read drops the resolved cgroup");

        // cg.dir is empty now: write through the fixture reader, whose dir is the fixture root
        ok = sm_fixture_set_file(&v2, v2.limit_file, "4000\n");
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, false), (OS_SYSTEM_MEMORY){ 4000, 3400 }),
                 "the next read resolves the cgroup again");
    }

    // without a cgroup namespace: our own cgroup is nested, and the tightest limit on the way up binds
    {
        char a[FILENAME_MAX + 1], b[FILENAME_MAX + 1], self_nested[FILENAME_MAX + 1];
        snprintfz(a, sizeof(a), "%s/a", dir);
        snprintfz(b, sizeof(b), "%s/a/b", dir);
        snprintfz(self_nested, sizeof(self_nested), "%s/self-nested", dir);

        bool ok = (mkdir(a, 0700) == 0 || errno == EEXIST) && (mkdir(b, 0700) == 0 || errno == EEXIST) &&
                  sm_fixture_set(self_nested, "0::/a/b\n");

        CGROUP_MEMORY_READER leaf = sm_fixture_reader(&cgroup_v2, b, self_nested);
        CGROUP_MEMORY_READER mid = sm_fixture_reader(&cgroup_v2, a, self_nested);
        CGROUP_MEMORY_READER root = sm_fixture_reader(&cgroup_v2, dir, self_nested);
        ok = ok && sm_fixture_set_all(&leaf, "max\n", "100\n", NULL) &&
             sm_fixture_set_all(&mid, "1000\n", "600\n", NULL) &&
             sm_fixture_set_all(&root, "5000\n", "4000\n", NULL);

        CGROUP_MEMORY_READER cg = sm_fixture_reader(&cgroup_v2, dir, self_nested);
        cg.dir[0] = '\0';
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, true), (OS_SYSTEM_MEMORY){ 1000, 400 }),
                 "the tightest ancestor limit binds, with that cgroup's usage");
        SM_CHECK(strcmp(cg.dir, b) == 0, "our own cgroup is resolved");

        // the root has the larger limit but the least room left (its other children use it)
        ok = sm_fixture_set_file(&root, root.limit_file, "5000\n") && sm_fixture_set_file(&root, root.usage_file, "4900\n");
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&cg, false), (OS_SYSTEM_MEMORY){ 1000, 100 }),
                 "an ancestor with a larger limit but less room bounds the available memory");

        CGROUP_MEMORY_READER unlimited = sm_fixture_reader(&cgroup_v2, dir, self_nested);
        unlimited.dir[0] = '\0';
        ok = sm_fixture_set_file(&mid, mid.limit_file, "max\n") && sm_fixture_set_file(&root, root.limit_file, "max\n");
        SM_CHECK(ok && sm_equal(os_system_memory_cgroup(&unlimited, true), OS_SYSTEM_MEMORY_EMPTY),
                 "no limit on the way up fails");

        const char *files[] = { "memory.max", "memory.current", "memory.stat" };
        for(size_t i = 0; i < sizeof(files) / sizeof(files[0]); i++) {
            (void)sm_fixture_set_file(&leaf, files[i], NULL);
            (void)sm_fixture_set_file(&mid, files[i], NULL);
        }
        (void)rmdir(b);
        (void)rmdir(a);
        (void)unlink(self_nested);
    }

    const char *files[] = { "memory.max", "memory.current", "memory.limit_in_bytes", "memory.usage_in_bytes", "memory.stat" };
    for(size_t i = 0; i < sizeof(files) / sizeof(files[0]); i++)
        (void)sm_fixture_set_file(&v2, files[i], NULL);
    (void)unlink(self_v1);
    (void)unlink(self_v2);
    (void)rmdir(dir);

    fprintf(stderr, "SYSTEM MEMORY: cgroup reader fixtures: %s\n", errors ? "FAILED" : "OK");
    return errors;
}
#endif

int os_system_memory_unittest(void) {
    int errors = 0;
    fprintf(stderr, "\nTesting system memory sampling...\n");

#if defined(OS_LINUX)
    errors += sm_cgroup_reader_unittest();
#endif

    // the published sample is process-wide: restore it at the end
    uint64_t saved_total = published.ram_total_bytes, saved_available = published.ram_available_bytes;
    usec_t saved_ut = published.sampled_ut;

    const OS_SYSTEM_MEMORY s1 = { .ram_total_bytes = 1000, .ram_available_bytes = 400 };
    system_memory_publish(s1);
    SM_CHECK(sm_equal(os_system_memory_cached(OS_SYSTEM_MEMORY_MAX_AGE_UT), s1), "a fresh sample is returned");
    SM_CHECK(sm_equal(os_system_memory_cached(0), s1), "a fresh sample is returned for any age");

    usec_t ut = published.sampled_ut;
    system_memory_publish(OS_SYSTEM_MEMORY_EMPTY);
    SM_CHECK(sm_equal(os_system_memory_cached(0), s1) && published.sampled_ut == ut,
             "a failed read keeps the previous values and sample time");

    system_memory_publish((OS_SYSTEM_MEMORY){ .ram_total_bytes = 0, .ram_available_bytes = 5 });
    SM_CHECK(sm_equal(os_system_memory_cached(0), s1) && published.sampled_ut == ut,
             "a sample without total memory is not published");

    __atomic_store_n(&published.sampled_ut, now_monotonic_usec() - OS_SYSTEM_MEMORY_MAX_AGE_UT - USEC_PER_SEC, __ATOMIC_RELEASE);
    SM_CHECK(!OS_SYSTEM_MEMORY_OK(os_system_memory_cached(OS_SYSTEM_MEMORY_MAX_AGE_UT)), "a stale sample is not returned as fresh");
    SM_CHECK(sm_equal(os_system_memory_cached(0), s1), "a stale sample is returned for any age");

    __atomic_store_n(&published.sampled_ut, 0, __ATOMIC_RELEASE);
    SM_CHECK(!OS_SYSTEM_MEMORY_OK(os_system_memory_cached(0)), "no sample returns empty");

    // a sample being written is never returned: the reader gives up and returns empty
    system_memory_publish(s1);
    __atomic_add_fetch(&published.seq, 1, __ATOMIC_RELEASE);
    SM_CHECK(!OS_SYSTEM_MEMORY_OK(os_system_memory_cached(0)), "a sample being written returns empty");
    __atomic_add_fetch(&published.seq, 1, __ATOMIC_RELEASE);
    SM_CHECK(sm_equal(os_system_memory_cached(0), s1), "a written sample is returned");

    // readers racing the writer must never get the fields of two different samples
    {
        __atomic_store_n(&sm_unittest_writer_stop, false, __ATOMIC_RELAXED);
        __atomic_store_n(&sm_unittest_writer_started, false, __ATOMIC_RELAXED);
        ND_THREAD *writer = nd_thread_create("SYSMEMTEST", NETDATA_THREAD_OPTION_MANUAL_JOIN, sm_unittest_writer, NULL);
        if(!writer) {
            fprintf(stderr, "SYSTEM MEMORY: FAILED: cannot create the writer thread\n");
            return 1;
        }

        for(int i = 0; i < 2000 && !__atomic_load_n(&sm_unittest_writer_started, __ATOMIC_ACQUIRE); i++)
            sleep_usec(USEC_PER_MS);

        if(!__atomic_load_n(&sm_unittest_writer_started, __ATOMIC_ACQUIRE)) {
            __atomic_store_n(&sm_unittest_writer_stop, true, __ATOMIC_RELAXED);
            nd_thread_join(writer);
            fprintf(stderr, "SYSTEM MEMORY: FAILED: the writer thread did not start\n");
            return 1;
        }

        // count the samples seen change, so that a pass needs reads overlapping the writer
        size_t reads = 0, mixed = 0, changes = 0;
        uint64_t last = 0;
        usec_t until_ut = now_monotonic_usec() + 500 * USEC_PER_MS;
        while(now_monotonic_usec() < until_ut) {
            OS_SYSTEM_MEMORY sm = os_system_memory_cached(0);
            if(!OS_SYSTEM_MEMORY_OK(sm))
                continue;

            reads++;
            if(sm.ram_total_bytes != sm.ram_available_bytes)
                mixed++;
            if(sm.ram_total_bytes != last) {
                changes++;
                last = sm.ram_total_bytes;
            }
        }

        __atomic_store_n(&sm_unittest_writer_stop, true, __ATOMIC_RELAXED);
        if(nd_thread_join(writer) != 0) {
            // the writer may still publish: the rest of the test cannot run
            fprintf(stderr, "SYSTEM MEMORY: FAILED: cannot join the writer thread\n");
            return 1;
        }

        fprintf(stderr, "SYSTEM MEMORY: %zu concurrent reads, %zu samples seen, %zu mixed\n", reads, changes, mixed);
        SM_CHECK(changes > 1, "concurrent reads overlap the writer");
        SM_CHECK(!mixed, "concurrent reads return whole samples");
    }

    // restore, then run the real sampler: it must publish a new sample and stop on request
    __atomic_store_n(&published.ram_total_bytes, saved_total, __ATOMIC_RELAXED);
    __atomic_store_n(&published.ram_available_bytes, saved_available, __ATOMIC_RELAXED);
    __atomic_store_n(&published.sampled_ut, saved_ut, __ATOMIC_RELEASE);

    os_system_memory_sampler_start();
    SM_CHECK(OS_SYSTEM_MEMORY_OK(os_system_memory()), "the first read returns system memory");

    usec_t before_ut = __atomic_load_n(&published.sampled_ut, __ATOMIC_ACQUIRE);
    for(int i = 0; i < 300 && __atomic_load_n(&published.sampled_ut, __ATOMIC_ACQUIRE) == before_ut; i++)
        sleep_usec(10 * USEC_PER_MS);
    SM_CHECK(__atomic_load_n(&published.sampled_ut, __ATOMIC_ACQUIRE) != before_ut, "the sampler publishes new samples");

    usec_t stop_ut = now_monotonic_usec();
    SM_CHECK(os_system_memory_sampler_stop(5 * USEC_PER_SEC), "the sampler stops on request");
    SM_CHECK(now_monotonic_usec() - stop_ut < 2 * USEC_PER_SEC, "the sampler stops without waiting for its tick");

    fprintf(stderr, "System memory sampling: %s\n", errors ? "FAILED" : "OK");
    return errors;
}
