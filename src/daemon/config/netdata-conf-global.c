// SPDX-License-Identifier: GPL-3.0-or-later

#include "netdata-conf-global.h"
#include "daemon/common.h"

// the most CPUs the Agent sizes its threads and caches for
#define NETDATA_CONF_CPUS_MAX 256

size_t netdata_conf_cpus(void) {
    static size_t processors = 0;
    static SPINLOCK spinlock = SPINLOCK_INITIALIZER;

    size_t cached_processors = __atomic_load_n(&processors, __ATOMIC_ACQUIRE);
    if(cached_processors)
        return cached_processors;

    spinlock_lock(&spinlock);
    size_t p = 0;

    cached_processors = __atomic_load_n(&processors, __ATOMIC_ACQUIRE);
    if(cached_processors)
        goto skip;

#if defined(OS_LINUX)
    p = os_read_cpuset_cpus("/sys/fs/cgroup/cpuset.cpus", p);
    if(!p)
        p = os_read_cpuset_cpus("/sys/fs/cgroup/cpuset/cpuset.cpus", p);
#endif

    if(!p)
        p = os_get_system_cpus_uncached();

    // a machine with more CPUs is not a configuration error
    if(p > NETDATA_CONF_CPUS_MAX)
        p = NETDATA_CONF_CPUS_MAX;

    // bounded while it is still signed: a negative value would wrap around in size_t,
    // and a huge one would size the per-CPU allocations and loops of the callers
    p = (size_t)inicfg_get_number_range(
        &netdata_config, CONFIG_SECTION_GLOBAL, "cpu cores", (long long)p, 1, NETDATA_CONF_CPUS_MAX);
    if(p < 1)
        p = 1;

    cached_processors = p;

    char buf[24];
    snprintfz(buf, sizeof(buf), "%zu", cached_processors);
    nd_setenv("NETDATA_CONF_CPUS", buf, 1);
    __atomic_store_n(&processors, cached_processors, __ATOMIC_RELEASE);

skip:
    spinlock_unlock(&spinlock);
    return cached_processors;
}

void netdata_conf_glibc_malloc_initialize(size_t wanted_arenas, size_t trim_threshold __maybe_unused) {
    wanted_arenas = inicfg_get_number(&netdata_config, CONFIG_SECTION_GLOBAL, "glibc malloc arena max for plugins", wanted_arenas);
    if(wanted_arenas < 1 || wanted_arenas > os_get_system_cpus_cached(true)) {
        if(wanted_arenas < 1) wanted_arenas = 1;
        else wanted_arenas = os_get_system_cpus_cached(true);
        inicfg_set_number(&netdata_config, CONFIG_SECTION_GLOBAL, "glibc malloc arena max for plugins", wanted_arenas);
        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "malloc arenas can be from 1 to %zu. Setting it to %zu",
               os_get_system_cpus_cached(true), wanted_arenas);
    }

    char buf[32];
    snprintfz(buf, sizeof(buf), "%zu", wanted_arenas);
    setenv("MALLOC_ARENA_MAX", buf, true);

#if defined(HAVE_C_MALLOPT)
    wanted_arenas = inicfg_get_number(&netdata_config, CONFIG_SECTION_GLOBAL, "glibc malloc arena max for netdata", wanted_arenas);
    if(wanted_arenas < 1 || wanted_arenas > os_get_system_cpus_cached(true)) {
        if(wanted_arenas < 1) wanted_arenas = 1;
        else wanted_arenas = os_get_system_cpus_cached(true);
        inicfg_set_number(&netdata_config, CONFIG_SECTION_GLOBAL, "glibc malloc arena max for netdata", wanted_arenas);
        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "malloc arenas can be from 1 to %zu. Setting it to %zu",
               os_get_system_cpus_cached(true), wanted_arenas);
    }
    mallopt(M_ARENA_MAX, (int)wanted_arenas);
    mallopt(M_TRIM_THRESHOLD, (int)trim_threshold);

#ifdef NETDATA_INTERNAL_CHECKS
    mallopt(M_PERTURB, 0x5A);
    // mallopt(M_MXFAST, 0);
#endif
#endif
}

void netdata_conf_section_global_stack_size(void) {
    FUNCTION_RUN_ONCE();

    uint64_t stack_size = inicfg_get_size_bytes(
        &netdata_config, CONFIG_SECTION_GLOBAL, "pthread stack size", ND_THREAD_STACK_SIZE_DEFAULT);

    nd_thread_set_stack_size(stack_size);
}

// libuv sizes the stacks of its own thread pool, independently of nd_thread_stack_size()
#define LIBUV_WORKER_THREAD_STACK_SIZE (8ULL * 1024 * 1024)

static uint64_t libuv_worker_thread_stack_size(void) {
    // libuv 1.45+ gives its pool threads a fixed 8 MiB stack (src/threadpool.c)
    if(uv_version() >= 0x012d00)
        return LIBUV_WORKER_THREAD_STACK_SIZE;

#if defined(OS_LINUX) || defined(OS_MACOS)
    // older libuv uses a finite RLIMIT_STACK, rounded down to a page (src/unix/thread.c thread_stack_size())
    struct rlimit rl;
    if(getrlimit(RLIMIT_STACK, &rl) == 0 && rl.rlim_cur != RLIM_INFINITY) {
        uint64_t size = (uint64_t)rl.rlim_cur - (uint64_t)rl.rlim_cur % os_get_system_page_size();
        if(size >= 8192 && size >= (uint64_t)PTHREAD_STACK_MIN)
            return size;
    }
#endif

    // otherwise the platform default applies (2 MiB on Linux, pthread or executable defaults elsewhere):
    // budget the 8 MiB of recent libuv, an overestimate on Linux
    return LIBUV_WORKER_THREAD_STACK_SIZE;
}

void libuv_initialize(void) {
    // libuv worker threads need to limited by the amount of memory the system has,
    // otherwise the system may refuse to create that many threads.

    // our original target
    libuv_worker_threads = (int)netdata_conf_cpus() * 6;

    OS_SYSTEM_MEMORY mem = os_system_memory();
    if(OS_SYSTEM_MEMORY_OK(mem)) {
        // we have memory information
        uint64_t mem_for_threads1 = mem.ram_total_bytes / 20;
        uint64_t mem_for_threads2 = mem.ram_available_bytes / 10;
        uint64_t mem_for_threads = MIN(mem_for_threads1, mem_for_threads2);

        int max_allowed_threads = (int)HOWMANY(mem_for_threads, libuv_worker_thread_stack_size());
        if(max_allowed_threads < MIN_LIBUV_WORKER_THREADS)
            max_allowed_threads = MIN_LIBUV_WORKER_THREADS;

        if(libuv_worker_threads > max_allowed_threads)
            libuv_worker_threads = max_allowed_threads;
    }

    libuv_worker_threads = MIN(MAX_LIBUV_WORKER_THREADS, MAX(MIN_LIBUV_WORKER_THREADS, libuv_worker_threads));

    libuv_worker_threads = (int)inicfg_get_number_range(
        &netdata_config, CONFIG_SECTION_GLOBAL, "libuv worker threads",
        libuv_worker_threads, MIN_LIBUV_WORKER_THREADS, MAX_LIBUV_WORKER_THREADS);

    char buf[20 + 1];
    snprintfz(buf, sizeof(buf) - 1, "%d", libuv_worker_threads);
    setenv("UV_THREADPOOL_SIZE", buf, 1);
}

void netdata_conf_section_global_hostname(void) {
    FUNCTION_RUN_ONCE();

    nd_runtime_paths_load_hostname_from_inicfg();
}

void netdata_conf_section_global(void) {
    FUNCTION_RUN_ONCE();

    netdata_conf_section_directories();
    netdata_conf_section_global_hostname();
    netdata_conf_section_global_wmi_timeout();

    nd_profile_setup(); // required for configuring the database
    netdata_conf_section_db();

    // --------------------------------------------------------------------
    // get various system parameters

    os_get_system_cpus_uncached();
    os_get_system_pid_max();
}

void netdata_conf_section_global_wmi_timeout(void) {
    // WMI startup timeout is Windows-only: the env var is consumed exclusively by the
    // Windows WMI collector. Guard here so the config key is not materialized into the
    // effective netdata.conf on other OSes, keeping behavior aligned with the docs.
#if defined(OS_WINDOWS)
    FUNCTION_RUN_ONCE();

    long long default_ms = 5000;
    long long configured = inicfg_get_number_range(
        &netdata_config, CONFIG_SECTION_GLOBAL, "wmi startup timeout",
        default_ms, 100, 60000);

    char buf[32];
    snprintfz(buf, sizeof(buf), "%lld", configured);
    nd_setenv("NETDATA_WMI_STARTUP_TIMEOUT_MS", buf, 1);
#endif
}

void netdata_conf_section_global_run_as_user(const char **user) {
    // --------------------------------------------------------------------
    // get the user we should run

    // IMPORTANT: this is required before web_files_uid()
    if(getuid() == 0) {
        *user = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "run as user", NETDATA_USER);
    }
    else {
        struct passwd *passwd = getpwuid(getuid());
        *user = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "run as user", (passwd && passwd->pw_name)?passwd->pw_name:"");
    }
}

