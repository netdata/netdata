// SPDX-License-Identifier: GPL-3.0-or-later

#include "../libnetdata.h"

out_of_memory_cb out_of_memory_callback = NULL;
void mallocz_register_out_of_memory_cb(out_of_memory_cb cb) {
    out_of_memory_callback = cb;
}

static __thread bool out_of_memory_running = false;

// ----------------------------------------------------------------------------
// The limits that make an allocation fail while RAM is still available:
// the commit limit (strict overcommit), RLIMIT_AS and RLIMIT_DATA.
// This runs after an allocation failed: stack buffers only.

// reserved values: a parsed or converted value is always below both
#define OOM_KIB_UNKNOWN   UINT64_MAX
#define OOM_KIB_UNLIMITED (UINT64_MAX - 1)

typedef struct {
    int overcommit;                 // vm.overcommit_memory, -1 when unknown
    uint64_t committed_kib;
    uint64_t commit_limit_kib;
    uint64_t vm_size_kib;           // unknown on Windows: the sampler's virtual_size is PagefileUsage + WorkingSetSize
    uint64_t vm_data_kib;           // read (Linux) and printed only when RLIMIT_DATA is finite
    uint64_t rlimit_as_kib;
    uint64_t rlimit_data_kib;
} OOM_MEMORY_LIMITS;

// Find "<key>: <digits> kB\n" at the start of a line of /proc/meminfo or /proc/<pid>/status.
// A line cut short by the read, another unit, or a value that does not fit is rejected.
static bool oom_proc_kib(const char *text, const char *key, uint64_t *kib) {
    size_t key_len = strlen(key);

    const char *s = text;
    while(s && *s) {
        if(strncmp(s, key, key_len) == 0 && s[key_len] == ':') {
            s += key_len + 1;
            while(*s == ' ' || *s == '\t')
                s++;

            if(*s < '0' || *s > '9')
                return false;

            uint64_t v = 0;
            for(; *s >= '0' && *s <= '9'; s++) {
                uint64_t digit = (uint64_t)(*s - '0');
                if(v > (OOM_KIB_UNLIMITED - 1 - digit) / 10)
                    return false;
                v = v * 10 + digit;
            }

            if(strncmp(s, " kB\n", 4) != 0)
                return false;

            *kib = v;
            return true;
        }

        s = strchr(s, '\n');
        if(s)
            s++;
    }

    return false;
}

#if defined(HAVE_SYS_RESOURCE_H) && !defined(OS_WINDOWS)
static uint64_t oom_rlimit_kib(int resource) {
    struct rlimit rl;
    if(getrlimit(resource, &rl) != 0)
        return OOM_KIB_UNKNOWN;

    if(rl.rlim_cur == RLIM_INFINITY)
        return OOM_KIB_UNLIMITED;

    return (uint64_t)rl.rlim_cur / 1024;
}
#endif

static void oom_memory_limits_read(OOM_MEMORY_LIMITS *ml, uint64_t vm_size_bytes) {
    *ml = (OOM_MEMORY_LIMITS){
        .overcommit = -1,
        .committed_kib = OOM_KIB_UNKNOWN,
        .commit_limit_kib = OOM_KIB_UNKNOWN,
        .vm_size_kib = vm_size_bytes ? vm_size_bytes / 1024 : OOM_KIB_UNKNOWN,
        .vm_data_kib = OOM_KIB_UNKNOWN,
        .rlimit_as_kib = OOM_KIB_UNKNOWN,
        .rlimit_data_kib = OOM_KIB_UNKNOWN,
    };

#if defined(HAVE_SYS_RESOURCE_H) && !defined(OS_WINDOWS)
    ml->rlimit_as_kib = oom_rlimit_kib(RLIMIT_AS);
    ml->rlimit_data_kib = oom_rlimit_kib(RLIMIT_DATA);
#endif

#if defined(OS_LINUX)
    char buf[4096 + 1];

    if(read_txt_file("/proc/sys/vm/overcommit_memory", buf, sizeof(buf)) == 0 &&
        buf[0] >= '0' && buf[0] <= '2' && buf[1] == '\n')
        ml->overcommit = buf[0] - '0';

    if(read_txt_file("/proc/meminfo", buf, sizeof(buf)) == 0) {
        if(!oom_proc_kib(buf, "Committed_AS", &ml->committed_kib))
            ml->committed_kib = OOM_KIB_UNKNOWN;
        if(!oom_proc_kib(buf, "CommitLimit", &ml->commit_limit_kib))
            ml->commit_limit_kib = OOM_KIB_UNKNOWN;
    }

    // RLIMIT_DATA is checked against VmData, not VmSize
    if(ml->rlimit_data_kib != OOM_KIB_UNLIMITED && ml->rlimit_data_kib != OOM_KIB_UNKNOWN &&
        read_txt_file("/proc/self/status", buf, sizeof(buf)) == 0 &&
        !oom_proc_kib(buf, "VmData", &ml->vm_data_kib))
        ml->vm_data_kib = OOM_KIB_UNKNOWN;
#endif
}

static const char *oom_kib_str(char *dst, size_t size, uint64_t kib) {
    if(kib == OOM_KIB_UNKNOWN)
        return "?";

    if(kib == OOM_KIB_UNLIMITED)
        return "unlimited";

    snprintfz(dst, size, "%" PRIu64 "KiB", kib);
    return dst;
}

static void oom_memory_limits_snprintf(char *dst, size_t size, const OOM_MEMORY_LIMITS *ml) {
    char overcommit[16], committed[32], commit_limit[32], vm_size[32], as[32], data[32], vm_data[32];

    if(ml->overcommit < 0)
        snprintfz(overcommit, sizeof(overcommit), "?");
    else
        snprintfz(overcommit, sizeof(overcommit), "%d", ml->overcommit);

    int n = snprintfz(dst, size,
                      "overcommit=%s commit=%s/%s VmSize=%s RLIMIT_AS=%s RLIMIT_DATA=%s",
                      overcommit,
                      oom_kib_str(committed, sizeof(committed), ml->committed_kib),
                      oom_kib_str(commit_limit, sizeof(commit_limit), ml->commit_limit_kib),
                      oom_kib_str(vm_size, sizeof(vm_size), ml->vm_size_kib),
                      oom_kib_str(as, sizeof(as), ml->rlimit_as_kib),
                      oom_kib_str(data, sizeof(data), ml->rlimit_data_kib));

    bool data_limited = ml->rlimit_data_kib != OOM_KIB_UNLIMITED && ml->rlimit_data_kib != OOM_KIB_UNKNOWN;
    if(data_limited && n > 0 && (size_t)n < size)
        snprintfz(dst + n, size - n, " VmData=%s", oom_kib_str(vm_data, sizeof(vm_data), ml->vm_data_kib));
}

#define OOM_MESSAGE_FORMAT                                          \
    "Out of memory on %s(%zu bytes)!\n"                             \
    "System memory available: %s, while our max RSS usage is: %s\n" \
    "O/S mmap limit: %llu, while our mmap count is: %zu\n"          \
    "Memory limits: %s\n"                                           \
    "Additional details: %s"

NEVER_INLINE_COLD NORETURN
void out_of_memory(const char *call, size_t size, const char *details) {
    int errno_saved = errno;

    if(unlikely(out_of_memory_running)) {
        errno = errno_saved;
        fatal("Out of memory on %s(%zu bytes) while already handling out-of-memory.\n"
              "Additional details: %s",
              call, size,
              details ? details : "none");
    }

    out_of_memory_running = true;

    exit_initiated_add(EXIT_REASON_OUT_OF_MEMORY);

    if(out_of_memory_callback)
        out_of_memory_callback();

    OS_PROCESS_MEMORY proc_mem = os_process_memory(0);
    uint64_t max_rss = OS_PROCESS_MEMORY_OK(proc_mem) ? proc_mem.max_rss : 0;

    char mem_available[64];
    char rss_used[64];

    OS_SYSTEM_MEMORY sm = os_system_memory_cached(0);
    size_snprintf(mem_available, sizeof(mem_available), sm.ram_available_bytes, "B", false);
    size_snprintf(rss_used, sizeof(rss_used), max_rss, "B", false);

    // these read /proc and may change errno, so call them before restoring errno
    unsigned long long mmap_limit = os_mmap_limit();

    OOM_MEMORY_LIMITS ml;
#if defined(OS_WINDOWS)
    oom_memory_limits_read(&ml, 0);
#else
    oom_memory_limits_read(&ml, OS_PROCESS_MEMORY_OK(proc_mem) ? proc_mem.virtual_size : 0);
#endif
    char limits[256];
    oom_memory_limits_snprintf(limits, sizeof(limits), &ml);

    errno = errno_saved;
    fatal(OOM_MESSAGE_FORMAT,
          call, size,
          mem_available, rss_used,
          mmap_limit, __atomic_load_n(&nd_mmap_count, __ATOMIC_RELAXED),
          limits,
          details ? details : "none");
}

// ----------------------------------------------------------------------------
// unit test of the memory limits line of the out of memory message

#define OOM_CHECK(cond, what) do {                                         \
        if(!(cond)) { errors++; fprintf(stderr, "  FAILED: %s\n", what); } \
        else fprintf(stderr, "  OK: %s\n", what);                          \
    } while(0)

int mallocz_out_of_memory_unittest(void) {
    int errors = 0;
    fprintf(stderr, "\nTesting the out of memory message...\n");

    const char *meminfo =
        "MemTotal:        4009864 kB\n"
        "CommitLimit:     2004932 kB\n"
        "Committed_AS:    1985692 kB\n";

    uint64_t kib = 0;
    OOM_CHECK(oom_proc_kib(meminfo, "CommitLimit", &kib) && kib == 2004932, "CommitLimit is parsed");
    OOM_CHECK(oom_proc_kib(meminfo, "Committed_AS", &kib) && kib == 1985692, "Committed_AS is parsed");
    OOM_CHECK(!oom_proc_kib(meminfo, "Commit", &kib), "a key prefix does not match");
    OOM_CHECK(!oom_proc_kib(meminfo, "VmData", &kib), "a missing key is not found");
    OOM_CHECK(!oom_proc_kib("CommitLimit:     2004932", "CommitLimit", &kib), "a line cut by the read is rejected");
    OOM_CHECK(!oom_proc_kib("CommitLimit:     2004932 MB\n", "CommitLimit", &kib), "another unit is rejected");
    OOM_CHECK(!oom_proc_kib("CommitLimit: x kB\n", "CommitLimit", &kib), "a value without digits is rejected");
    OOM_CHECK(!oom_proc_kib("CommitLimit:     2004932 kB", "CommitLimit", &kib), "a unit without its newline is rejected");
    OOM_CHECK(oom_proc_kib("CommitLimit: 18446744073709551613 kB\n", "CommitLimit", &kib) && kib == UINT64_MAX - 2,
              "the largest value below the reserved ones is parsed");
    OOM_CHECK(!oom_proc_kib("CommitLimit: 18446744073709551614 kB\n", "CommitLimit", &kib), "the unlimited value is rejected");
    OOM_CHECK(!oom_proc_kib("CommitLimit: 18446744073709551615 kB\n", "CommitLimit", &kib), "the unknown value is rejected");
    OOM_CHECK(!oom_proc_kib("CommitLimit: 18446744073709551616 kB\n", "CommitLimit", &kib), "overflow is rejected");
    OOM_CHECK(oom_proc_kib("Name:\tnetdata\nVmData:\t  123456 kB\n", "VmData", &kib) && kib == 123456,
              "a /proc/self/status line is parsed");

    char line[256];
    OOM_MEMORY_LIMITS ml = {
        .overcommit = 2, .committed_kib = 1985692, .commit_limit_kib = 2004932, .vm_size_kib = 589200,
        .vm_data_kib = OOM_KIB_UNKNOWN, .rlimit_as_kib = OOM_KIB_UNLIMITED, .rlimit_data_kib = OOM_KIB_UNLIMITED,
    };
    oom_memory_limits_snprintf(line, sizeof(line), &ml);
    OOM_CHECK(strcmp(line, "overcommit=2 commit=1985692KiB/2004932KiB VmSize=589200KiB "
                           "RLIMIT_AS=unlimited RLIMIT_DATA=unlimited") == 0, "the strict overcommit line");

    ml = (OOM_MEMORY_LIMITS){
        .overcommit = -1, .committed_kib = OOM_KIB_UNKNOWN, .commit_limit_kib = OOM_KIB_UNKNOWN,
        .vm_size_kib = OOM_KIB_UNKNOWN, .vm_data_kib = 1048000, .rlimit_as_kib = 1572864, .rlimit_data_kib = 1048576,
    };
    oom_memory_limits_snprintf(line, sizeof(line), &ml);
    OOM_CHECK(strcmp(line, "overcommit=? commit=?/? VmSize=? RLIMIT_AS=1572864KiB RLIMIT_DATA=1048576KiB "
                           "VmData=1048000KiB") == 0, "unknown values and finite rlimits");

    ml.vm_data_kib = OOM_KIB_UNKNOWN;
    oom_memory_limits_snprintf(line, sizeof(line), &ml);
    OOM_CHECK(strcmp(line, "overcommit=? commit=?/? VmSize=? RLIMIT_AS=1572864KiB RLIMIT_DATA=1048576KiB "
                           "VmData=?") == 0, "a finite RLIMIT_DATA without VmData shows it unknown");

    // the daemon status file keeps 511 bytes of the message (fatal.message[512] in src/daemon/status-file.h):
    // with the widest values, everything before the details must fit; long details are cut there (the log has them)
    ml = (OOM_MEMORY_LIMITS){
        .overcommit = 2, .committed_kib = OOM_KIB_UNLIMITED - 1, .commit_limit_kib = OOM_KIB_UNLIMITED - 1,
        .vm_size_kib = OOM_KIB_UNLIMITED - 1, .vm_data_kib = OOM_KIB_UNLIMITED - 1,
        .rlimit_as_kib = OOM_KIB_UNLIMITED - 1, .rlimit_data_kib = OOM_KIB_UNLIMITED - 1,
    };
    oom_memory_limits_snprintf(line, sizeof(line), &ml);
    OOM_CHECK(strstr(line, " VmData=18446744073709551613KiB") != NULL, "the widest line is not truncated");

    char msg[1024];
    snprintfz(msg, sizeof(msg), OOM_MESSAGE_FORMAT,
              "aral_create_page___no_lock_needed", (size_t)SIZE_MAX, "1023.99GiB", "1023.99GiB",
              (unsigned long long)UINT64_MAX, (size_t)SIZE_MAX, line, "");
    fprintf(stderr, "  the widest message without details is %zu bytes\n", strlen(msg));
    OOM_CHECK(strlen(msg) <= 511, "the widest message without details fits the status file");

    // the live reader on this host
    oom_memory_limits_read(&ml, 4096);
    oom_memory_limits_snprintf(line, sizeof(line), &ml);
    fprintf(stderr, "  this host: %s\n", line);
    OOM_CHECK(ml.vm_size_kib == 4, "the live reader keeps the given virtual size");
#if defined(HAVE_SYS_RESOURCE_H) && !defined(OS_WINDOWS)
    OOM_CHECK(ml.rlimit_as_kib != OOM_KIB_UNKNOWN && ml.rlimit_data_kib != OOM_KIB_UNKNOWN,
              "the live reader gets the rlimits");
#endif
#if defined(OS_LINUX)
    OOM_CHECK(ml.overcommit >= 0 && ml.overcommit <= 2, "the live reader gets the overcommit mode");
    OOM_CHECK(ml.committed_kib != OOM_KIB_UNKNOWN && ml.commit_limit_kib != OOM_KIB_UNKNOWN,
              "the live reader gets the commit counters");
#endif

    fprintf(stderr, "OUT OF MEMORY MESSAGE: %s\n", errors ? "FAILED" : "OK");
    return errors;
}

#undef OOM_CHECK

// ----------------------------------------------------------------------------
// memory allocation functions that handle failures

// although netdata does not use memory allocations too often (netdata tries to
// maintain its memory footprint stable during runtime, i.e. all buffers are
// allocated during initialization and are adapted to current use throughout
// its lifetime), these can be used to override the default system allocation
// routines.

#ifdef NETDATA_TRACE_ALLOCATIONS
#warning NETDATA_TRACE_ALLOCATIONS ENABLED
#include "Judy.h"

#if defined(HAVE_DLSYM) && defined(ENABLE_DLSYM)
#include <dlfcn.h>

#ifndef MALLOC_ALIGNMENT
#define MALLOC_ALIGNMENT (sizeof(uintptr_t) * 2)
#endif

typedef void (*libc_function_t)(void);

static void *malloc_first_run(size_t size);
static void *(*libc_malloc)(size_t) = malloc_first_run;

static void *calloc_first_run(size_t n, size_t size);
static void *(*libc_calloc)(size_t, size_t) = calloc_first_run;

static void *realloc_first_run(void *ptr, size_t size);
static void *(*libc_realloc)(void *, size_t) = realloc_first_run;

static void free_first_run(void *ptr);
static void (*libc_free)(void *) = free_first_run;

static char *strdup_first_run(const char *s);
static char *(*libc_strdup)(const char *) = strdup_first_run;

static char *strndup_first_run(const char *s, size_t len);
static char *(*libc_strndup)(const char *, size_t) = strndup_first_run;

static size_t malloc_usable_size_first_run(void *ptr);
#ifdef HAVE_MALLOC_USABLE_SIZE
static size_t (*libc_malloc_usable_size)(void *) = malloc_usable_size_first_run;
#else
static size_t (*libc_malloc_usable_size)(void *) = NULL;
#endif

#define DLSYM_BOOTSTRAP_BUFFER_SIZE (1024 * 1024)
#define DLSYM_BOOTSTRAP_MAGIC 0xD157B007U

struct dlsym_bootstrap_header {
    size_t size;
    uint32_t magic;
};

#define DLSYM_BOOTSTRAP_HEADER_SIZE \
    (((sizeof(struct dlsym_bootstrap_header) + MALLOC_ALIGNMENT - 1) / MALLOC_ALIGNMENT) * MALLOC_ALIGNMENT)

static uint8_t dlsym_bootstrap_buffer[DLSYM_BOOTSTRAP_BUFFER_SIZE]
    __attribute__((aligned(sizeof(uintptr_t) * 2)));
static size_t dlsym_bootstrap_used = 0;
static __thread size_t dlsym_bootstrap_depth = 0;

static size_t dlsym_bootstrap_align_size(size_t size) {
    size_t rem = size % MALLOC_ALIGNMENT;
    return rem ? size + MALLOC_ALIGNMENT - rem : size;
}

static bool dlsym_bootstrap_active(void) {
    return dlsym_bootstrap_depth != 0;
}

static void dlsym_bootstrap_abort(void) {
    static const char msg[] = "FATAL: dlsym() bootstrap allocator exhausted.\n";
    if(write(STDERR_FILENO, msg, sizeof(msg) - 1) < 0) {
        // best effort
    }
    abort();
}

static bool dlsym_bootstrap_contains(const void *ptr) {
    uintptr_t addr = (uintptr_t)ptr;
    uintptr_t base = (uintptr_t)dlsym_bootstrap_buffer;
    return addr >= base + DLSYM_BOOTSTRAP_HEADER_SIZE && addr < base + sizeof(dlsym_bootstrap_buffer);
}

static struct dlsym_bootstrap_header *dlsym_bootstrap_header(void *ptr) {
    if(!dlsym_bootstrap_contains(ptr))
        return NULL;

    struct dlsym_bootstrap_header *hdr =
        (struct dlsym_bootstrap_header *)((uint8_t *)ptr - DLSYM_BOOTSTRAP_HEADER_SIZE);

    return hdr->magic == DLSYM_BOOTSTRAP_MAGIC ? hdr : NULL;
}

static void *dlsym_bootstrap_malloc(size_t size) {
    if(!size)
        size = 1;

    if(size > SIZE_MAX - DLSYM_BOOTSTRAP_HEADER_SIZE)
        dlsym_bootstrap_abort();

    size_t requested = DLSYM_BOOTSTRAP_HEADER_SIZE + size;
    if(requested > SIZE_MAX - MALLOC_ALIGNMENT)
        dlsym_bootstrap_abort();

    size_t total = dlsym_bootstrap_align_size(requested);

    while(true) {
        size_t used = __atomic_load_n(&dlsym_bootstrap_used, __ATOMIC_RELAXED);
        size_t aligned_used = dlsym_bootstrap_align_size(used);

        if(aligned_used > DLSYM_BOOTSTRAP_BUFFER_SIZE || total > DLSYM_BOOTSTRAP_BUFFER_SIZE - aligned_used)
            dlsym_bootstrap_abort();

        size_t next = aligned_used + total;
        if(__atomic_compare_exchange_n(&dlsym_bootstrap_used, &used, next, false, __ATOMIC_RELAXED, __ATOMIC_RELAXED)) {
            struct dlsym_bootstrap_header *hdr =
                (struct dlsym_bootstrap_header *)&dlsym_bootstrap_buffer[aligned_used];
            hdr->size = size;
            hdr->magic = DLSYM_BOOTSTRAP_MAGIC;
            return &dlsym_bootstrap_buffer[aligned_used + DLSYM_BOOTSTRAP_HEADER_SIZE];
        }
    }
}

static void *dlsym_bootstrap_calloc(size_t n, size_t size) {
    if(size && n > SIZE_MAX / size)
        dlsym_bootstrap_abort();

    size_t bytes = n * size;
    void *ptr = dlsym_bootstrap_malloc(bytes);
    memset(ptr, 0, bytes);
    return ptr;
}

static void *dlsym_bootstrap_realloc(void *ptr, size_t size) {
    if(!ptr)
        return dlsym_bootstrap_malloc(size);

    struct dlsym_bootstrap_header *hdr = dlsym_bootstrap_header(ptr);
    if(!hdr)
        dlsym_bootstrap_abort();

    void *new_ptr = dlsym_bootstrap_malloc(size);
    memcpy(new_ptr, ptr, MIN(hdr->size, size));
    return new_ptr;
}

static char *dlsym_bootstrap_strdup(const char *s) {
    size_t len = strnlen(s, SIZE_MAX - 1);
    if(unlikely(len == SIZE_MAX - 1))
        dlsym_bootstrap_abort();

    size_t size = len + 1;
    char *ptr = dlsym_bootstrap_malloc(size);
    memcpy(ptr, s, size);
    return ptr;
}

static char *dlsym_bootstrap_strndup(const char *s, size_t len) {
    size_t bytes = strnlen(s, len);
    if(unlikely(bytes == SIZE_MAX))
        dlsym_bootstrap_abort();

    char *ptr = dlsym_bootstrap_malloc(bytes + 1);
    memcpy(ptr, s, bytes);
    ptr[bytes] = '\0';
    return ptr;
}

static bool dlsym_bootstrap_free(void *ptr) {
    return dlsym_bootstrap_header(ptr) != NULL;
}

static size_t dlsym_bootstrap_usable_size(void *ptr) {
    struct dlsym_bootstrap_header *hdr = dlsym_bootstrap_header(ptr);
    return hdr ? hdr->size : 0;
}

static void link_system_library_function(libc_function_t *func_pptr, const char *name, bool required) {
    dlsym_bootstrap_depth++;
    libc_function_t func = dlsym(RTLD_NEXT, name);
    dlsym_bootstrap_depth--;

    if(!func && required) {
        // Report without allocating, then abort. fprintf() may call malloc(),
        // which at this point (bootstrap inactive, libc allocator still
        // unresolved and *func_pptr about to be NULL) would recurse into the
        // first-run resolver or dereference a NULL libc function pointer.
        // Mirror dlsym_bootstrap_abort() and use write(2). name is always a
        // string literal, so strlen() is safe and allocation-free here.
        static const char pre[] = "FATAL: Cannot find system's ";
        static const char post[] = "() function.\n";
        if(write(STDERR_FILENO, pre, sizeof(pre) - 1) < 0) { /* best effort */ }
        if(write(STDERR_FILENO, name, strlen(name)) < 0) { /* best effort */ }
        if(write(STDERR_FILENO, post, sizeof(post) - 1) < 0) { /* best effort */ }
        abort();
    }

    *func_pptr = func;
}

static void *malloc_first_run(size_t size) {
    link_system_library_function((libc_function_t *) &libc_malloc, "malloc", true);
    return libc_malloc(size);
}

static void *calloc_first_run(size_t n, size_t size) {
    link_system_library_function((libc_function_t *) &libc_calloc, "calloc", true);
    return libc_calloc(n, size);
}

static void *realloc_first_run(void *ptr, size_t size) {
    link_system_library_function((libc_function_t *) &libc_realloc, "realloc", true);
    return libc_realloc(ptr, size);
}

static void free_first_run(void *ptr) {
    link_system_library_function((libc_function_t *) &libc_free, "free", true);
    libc_free(ptr);
}

static char *strdup_first_run(const char *s) {
    link_system_library_function((libc_function_t *) &libc_strdup, "strdup", true);
    return libc_strdup(s);
}

static char *strndup_first_run(const char *s, size_t len) {
    link_system_library_function((libc_function_t *) &libc_strndup, "strndup", true);
    return libc_strndup(s, len);
}

static size_t malloc_usable_size_first_run(void *ptr) {
    link_system_library_function((libc_function_t *) &libc_malloc_usable_size, "malloc_usable_size", false);

    if(libc_malloc_usable_size)
        return libc_malloc_usable_size(ptr);
    else
        return 0;
}

void *malloc(size_t size) {
    if(unlikely(dlsym_bootstrap_active()))
        return dlsym_bootstrap_malloc(size);

    return mallocz(size);
}

void *calloc(size_t n, size_t size) {
    if(unlikely(dlsym_bootstrap_active()))
        return dlsym_bootstrap_calloc(n, size);

    return callocz(n, size);
}

void *realloc(void *ptr, size_t size) {
    if(unlikely(dlsym_bootstrap_contains(ptr)))
        return dlsym_bootstrap_realloc(ptr, size);

    if(unlikely(dlsym_bootstrap_active())) {
        if(!ptr)
            return dlsym_bootstrap_realloc(ptr, size);

        if(libc_realloc != realloc_first_run)
            return libc_realloc(ptr, size);

        dlsym_bootstrap_abort();
    }

    return reallocz(ptr, size);
}

void *reallocarray(void *ptr, size_t n, size_t size) {
    if(unlikely(size && n > SIZE_MAX / size)) {
        if(unlikely(dlsym_bootstrap_active()))
            dlsym_bootstrap_abort();

        fatal("reallocarray() cannot allocate %zu members of %zu bytes.", n, size);
    }

    size_t bytes = n * size;

    if(unlikely(dlsym_bootstrap_contains(ptr)))
        return dlsym_bootstrap_realloc(ptr, bytes);

    if(unlikely(dlsym_bootstrap_active())) {
        if(!ptr)
            return dlsym_bootstrap_realloc(ptr, bytes);

        if(libc_realloc != realloc_first_run)
            return libc_realloc(ptr, bytes);

        dlsym_bootstrap_abort();
    }

    return reallocz(ptr, bytes);
}

void free(void *ptr) {
    if(unlikely(dlsym_bootstrap_free(ptr)))
        return;

    if(unlikely(dlsym_bootstrap_active())) {
        if(libc_free != free_first_run)
            libc_free(ptr);

        return;
    }

    freez(ptr);
}

char *strdup(const char *s) {
    if(unlikely(dlsym_bootstrap_active()))
        return dlsym_bootstrap_strdup(s);

    return strdupz(s);
}

char *strndup(const char *s, size_t len) {
    if(unlikely(dlsym_bootstrap_active()))
        return dlsym_bootstrap_strndup(s, len);

    return strndupz(s, len);
}

size_t malloc_usable_size(void *ptr) {
    if(unlikely(dlsym_bootstrap_contains(ptr)))
        return dlsym_bootstrap_usable_size(ptr);

    if(unlikely(dlsym_bootstrap_active()))
        return 0;

    return mallocz_usable_size(ptr);
}
#else // !HAVE_DLSYM

static void *(*libc_malloc)(size_t) = malloc;
static void *(*libc_calloc)(size_t, size_t) = calloc;
static void *(*libc_realloc)(void *, size_t) = realloc;
static void (*libc_free)(void *) = free;

#ifdef HAVE_MALLOC_USABLE_SIZE
static size_t (*libc_malloc_usable_size)(void *) = malloc_usable_size;
#else
static size_t (*libc_malloc_usable_size)(void *) = NULL;
#endif

#endif // HAVE_DLSYM


void posix_memfree(void *ptr) {
    libc_free(ptr);
}

struct malloc_header_signature {
    uint32_t magic;
    uint32_t size;
    struct malloc_trace *trace;
};

struct malloc_header {
    struct malloc_header_signature signature;
    uint8_t padding[(sizeof(struct malloc_header_signature) % MALLOC_ALIGNMENT) ? MALLOC_ALIGNMENT - (sizeof(struct malloc_header_signature) % MALLOC_ALIGNMENT) : 0];
    uint8_t data[];
};

#define MALLOC_HEADER_MAGIC 0x0BADCAFEU

static const uint8_t malloc_header_magic_salt;

static uint32_t malloc_header_magic(const struct malloc_header *t) {
    uintptr_t value = (uintptr_t)t ^ (uintptr_t)&malloc_header_magic_salt;

#if UINTPTR_MAX > UINT32_MAX
    value ^= value >> 32;
#endif

    return (uint32_t)value ^ MALLOC_HEADER_MAGIC;
}

static size_t malloc_header_size = sizeof(struct malloc_header);

int malloc_trace_compare(void *A, void *B) {
    struct malloc_trace *a = A;
    struct malloc_trace *b = B;
    return strcmp(a->function, b->function);
}

static avl_tree_lock malloc_trace_index = {
    .avl_tree = {
        .root = NULL,
        .compar = malloc_trace_compare},
    .rwlock = AVL_LOCK_INITIALIZER
};

int malloc_trace_walkthrough(int (*callback)(void *item, void *data), void *data) {
    return avl_traverse_lock(&malloc_trace_index, callback, data);
}

NEVERNULL WARNUNUSED
    static struct malloc_trace *malloc_trace_find_or_create(const char *file, const char *function, size_t line) {
    struct malloc_trace tmp = {
        .line = line,
        .function = function,
        .file = file,
    };

    struct malloc_trace *t = (struct malloc_trace *)avl_search_lock(&malloc_trace_index, (avl_t *)&tmp);
    if(!t) {
        t = libc_calloc(1, sizeof(struct malloc_trace));
        if(!t) fatal("No memory");
        t->line = line;
        t->function = function;
        t->file = file;

        struct malloc_trace *t2 = (struct malloc_trace *)avl_insert_lock(&malloc_trace_index, (avl_t *)t);
        if(t2 != t)
            free(t);

        t = t2;
    }

    if(!t)
        fatal("Cannot insert to AVL");

    return t;
}

void malloc_trace_mmap(size_t size) {
    struct malloc_trace *p = malloc_trace_find_or_create("unknown", "netdata_mmap", 1);
    size_t_atomic_count(add, p->mmap_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);
}

void malloc_trace_munmap(size_t size) {
    struct malloc_trace *p = malloc_trace_find_or_create("unknown", "netdata_mmap", 1);
    size_t_atomic_count(add, p->munmap_calls, 1);
    size_t_atomic_count(sub, p->allocations, 1);
    size_t_atomic_bytes(sub, p->bytes, size);
}

void *mallocz_int(size_t size, const char *file, const char *function, size_t line) {
    if(unlikely(size > SIZE_MAX - malloc_header_size))
        fatal("mallocz() cannot allocate %zu bytes of memory.", size);

    struct malloc_trace *p = malloc_trace_find_or_create(file, function, line);

    size_t_atomic_count(add, p->malloc_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);

    struct malloc_header *t = (struct malloc_header *)libc_malloc(malloc_header_size + size);
    if (unlikely(!t)) fatal("mallocz() cannot allocate %zu bytes of memory (%zu with header).", size, malloc_header_size + size);
    t->signature.trace = p;
    t->signature.size = size;
    t->signature.magic = malloc_header_magic(t);

#ifdef NETDATA_INTERNAL_CHECKS
    for(ssize_t i = 0; i < (ssize_t)sizeof(t->padding) ;i++) // signed to avoid compiler warning when zero-padded
        t->padding[i] = 0xFF;
#endif

    return (void *)&t->data;
}

void *callocz_int(size_t nmemb, size_t size, const char *file, const char *function, size_t line) {
    if(unlikely(size && nmemb > (SIZE_MAX - malloc_header_size) / size))
        fatal("callocz() cannot allocate %zu members of %zu bytes.", nmemb, size);

    struct malloc_trace *p = malloc_trace_find_or_create(file, function, line);
    size = nmemb * size;

    size_t_atomic_count(add, p->calloc_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);

    struct malloc_header *t = (struct malloc_header *)libc_calloc(1, malloc_header_size + size);
    if (unlikely(!t)) fatal("mallocz() cannot allocate %zu bytes of memory (%zu with header).", size, malloc_header_size + size);
    t->signature.trace = p;
    t->signature.size = size;
    t->signature.magic = malloc_header_magic(t);

#ifdef NETDATA_INTERNAL_CHECKS
    for(ssize_t i = 0; i < (ssize_t)sizeof(t->padding) ;i++) // signed to avoid compiler warning when zero-padded
        t->padding[i] = 0xFF;
#endif

    return &t->data;
}

char *strdupz_int(const char *s, const char *file, const char *function, size_t line) {
    struct malloc_trace *p = malloc_trace_find_or_create(file, function, line);
    size_t size = strlen(s) + 1;
    if(unlikely(size > SIZE_MAX - malloc_header_size))
        fatal("strdupz() cannot allocate %zu bytes of memory.", size);

    size_t_atomic_count(add, p->strdup_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);

    struct malloc_header *t = (struct malloc_header *)libc_malloc(malloc_header_size + size);
    if (unlikely(!t)) fatal("strdupz() cannot allocate %zu bytes of memory (%zu with header).", size, malloc_header_size + size);
    t->signature.trace = p;
    t->signature.size = size;
    t->signature.magic = malloc_header_magic(t);

#ifdef NETDATA_INTERNAL_CHECKS
    for(ssize_t i = 0; i < (ssize_t)sizeof(t->padding) ;i++) // signed to avoid compiler warning when zero-padded
        t->padding[i] = 0xFF;
#endif

    memcpy(&t->data, s, size);
    return (char *)&t->data;
}

char *strndupz_int(const char *s, size_t len, const char *file, const char *function, size_t line) {
    struct malloc_trace *p = malloc_trace_find_or_create(file, function, line);
    size_t bytes = strnlen(s, len);
    if (unlikely(bytes >= SIZE_MAX - malloc_header_size))
        fatal("strndupz() cannot allocate %zu bytes of memory.", bytes);

    size_t size = bytes + 1;

    size_t_atomic_count(add, p->strdup_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);

    struct malloc_header *t = (struct malloc_header *)libc_malloc(malloc_header_size + size);
    if (unlikely(!t)) fatal("strndupz() cannot allocate %zu bytes of memory (%zu with header).", size, malloc_header_size + size);
    t->signature.trace = p;
    t->signature.size = size;
    t->signature.magic = malloc_header_magic(t);

#ifdef NETDATA_INTERNAL_CHECKS
    for(ssize_t i = 0; i < (ssize_t)sizeof(t->padding) ;i++) // signed to avoid compiler warning when zero-padded
        t->padding[i] = 0xFF;
#endif

    memcpy(&t->data, s, bytes);
    t->data[bytes] = '\0';
    return (char *)&t->data;
}

static struct malloc_header *malloc_get_header(void *ptr, const char *caller, const char *file, const char *function, size_t line) {
    if(!ptr)
        return NULL;

    uint8_t *ret = (uint8_t *)ptr - malloc_header_size;
    struct malloc_header *t = (struct malloc_header *)ret;

    if(t->signature.magic != malloc_header_magic(t)) {
        netdata_log_error("pointer %p is not our pointer (called %s() from %zu@%s, %s()).", ptr, caller, line, file, function);
        return NULL;
    }

    return t;
}

void *reallocz_int(void *ptr, size_t size, const char *file, const char *function, size_t line) {
    if(!ptr) return mallocz_int(size, file, function, line);

    struct malloc_header *t = malloc_get_header(ptr, __FUNCTION__, file, function, line);
    if(!t)
        return libc_realloc(ptr, size);

    if(t->signature.size == size) return ptr;
    if(unlikely(size > SIZE_MAX - malloc_header_size))
        fatal("reallocz() cannot allocate %zu bytes of memory.", size);

    size_t_atomic_count(add, t->signature.trace->free_calls, 1);
    size_t_atomic_count(sub, t->signature.trace->allocations, 1);
    size_t_atomic_bytes(sub, t->signature.trace->bytes, t->signature.size);

    struct malloc_trace *p = malloc_trace_find_or_create(file, function, line);
    size_t_atomic_count(add, p->realloc_calls, 1);
    size_t_atomic_count(add, p->allocations, 1);
    size_t_atomic_bytes(add, p->bytes, size);

    t = (struct malloc_header *)libc_realloc(t, malloc_header_size + size);
    if (unlikely(!t)) fatal("reallocz() cannot allocate %zu bytes of memory (%zu with header).", size, malloc_header_size + size);
    t->signature.trace = p;
    t->signature.size = size;
    t->signature.magic = malloc_header_magic(t);

#ifdef NETDATA_INTERNAL_CHECKS
    for(ssize_t i = 0; i < (ssize_t)sizeof(t->padding) ;i++) // signed to avoid compiler warning when zero-padded
        t->padding[i] = 0xFF;
#endif

    return (void *)&t->data;
}

size_t mallocz_usable_size_int(void *ptr, const char *file, const char *function, size_t line) {
    if(unlikely(!ptr)) return 0;

    struct malloc_header *t = malloc_get_header(ptr, __FUNCTION__, file, function, line);
    if(!t) {
        if(libc_malloc_usable_size)
            return libc_malloc_usable_size(ptr);
        else
            return 0;
    }

    return t->signature.size;
}

void freez_int(void *ptr, const char *file, const char *function, size_t line) {
    if(unlikely(!ptr)) return;

    struct malloc_header *t = malloc_get_header(ptr, __FUNCTION__, file, function, line);
    if(!t) {
        libc_free(ptr);
        return;
    }

    size_t_atomic_count(add, t->signature.trace->free_calls, 1);
    size_t_atomic_count(sub, t->signature.trace->allocations, 1);
    size_t_atomic_bytes(sub, t->signature.trace->bytes, t->signature.size);

#ifdef NETDATA_INTERNAL_CHECKS
    // it should crash if it is used after freeing it
    memset(t, 0, malloc_header_size + t->signature.size);
#endif

    libc_free(t);
}
#else

ALWAYS_INLINE MALLOCLIKE NEVERNULL WARNUNUSED
char *strdupz(const char *s) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_STRDUP);

    char *t = strdup(s);
    if (unlikely(!t))
        out_of_memory(__FUNCTION__ , strlen(s) + 1, NULL);

    return t;
}

ALWAYS_INLINE MALLOCLIKE NEVERNULL WARNUNUSED
char *strndupz(const char *s, size_t len) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_STRNDUP);

    char *t = strndup(s, len);
    if (unlikely(!t))
        out_of_memory(__FUNCTION__ , len + 1, NULL);

    return t;
}

// If ptr is NULL, no operation is performed.
ALWAYS_INLINE
void freez(void *ptr) {
    if(likely(ptr)) {
        workers_memory_call(WORKERS_MEMORY_CALL_LIBC_FREE);
        free(ptr);
    }
}

ALWAYS_INLINE MALLOCLIKE NEVERNULL WARNUNUSED
void *mallocz(size_t size) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_MALLOC);
    void *p = malloc(size);
    if (unlikely(!p))
        out_of_memory(__FUNCTION__, size, NULL);

    return p;
}

ALWAYS_INLINE MALLOCLIKE NEVERNULL WARNUNUSED
void *callocz(size_t nmemb, size_t size) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_CALLOC);
    void *p = calloc(nmemb, size);
    if (unlikely(!p))
        out_of_memory(__FUNCTION__, nmemb * size, NULL);

    return p;
}

ALWAYS_INLINE MALLOCLIKE NEVERNULL WARNUNUSED
void *reallocz(void *ptr, size_t size) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_REALLOC);
    void *p = realloc(ptr, size);
    if (unlikely(!p))
        out_of_memory(__FUNCTION__, size, NULL);

    return p;
}

ALWAYS_INLINE
int posix_memalignz(void **memptr, size_t alignment, size_t size) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_POSIX_MEMALIGN);
    int rc = posix_memalign(memptr, alignment, size);
    if(unlikely(rc)) {
        // posix_memalign() returns the error, it does not set errno
        errno = rc;
        out_of_memory(__FUNCTION__, size, NULL);
    }

    return rc;
}

ALWAYS_INLINE
void posix_memalign_freez(void *ptr) {
    workers_memory_call(WORKERS_MEMORY_CALL_LIBC_POSIX_MEMALIGN_FREE);
    // On Windows posix_memalign maps to _aligned_malloc; _aligned_free is
    // required to release it — free() on _aligned_malloc memory is undefined
    // and triggers STATUS_HEAP_CORRUPTION (c0000374).
#ifdef OS_WINDOWS
    _aligned_free(ptr);
#else
    free(ptr);
#endif
}
#endif

void mallocz_release_as_much_memory_to_the_system(void) {
#if defined(HAVE_C_MALLOC_TRIM)
    static SPINLOCK spinlock = SPINLOCK_INITIALIZER;
    if(spinlock_trylock(&spinlock)) {
        malloc_trim(0);
        spinlock_unlock(&spinlock);
    }
#endif
}
