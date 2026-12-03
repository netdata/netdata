// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_OS_H
#define NETDATA_OS_H

#if defined(OS_LINUX) || defined(OS_FREEBSD) || defined(OS_MACOS)
#include <sys/syscall.h>
#endif

#include "system_memory.h"
#include "random.h"
#include "timestamps.h"
#include "setproctitle.h"
#include "close_range.h"
#include "setresuid.h"
#include "setresgid.h"
#include "getgrouplist.h"
#include "adjtimex.h"
#include "gettid.h"
#include "get_pid_max.h"
#include "get_system_cpus.h"
#include "get_system_pagesize.h"
#include "sleep.h"
#include "uuid_generate.h"
#include "setenv.h"
#include "strndup.h"
#include "hostname.h"
#include "socket_egress_interface.h"
#include "os-freebsd-wrappers.h"
#include "os-macos-wrappers.h"
#include "os-windows-wrappers.h"
#include "system-maps/cached-uid-gid-names.h"
#include "system-maps/cached-sid-username.h"
#include "windows-perflib/perflib.h"
#include "windows-pdh/windows-pdh.h"
#include "disk_space.h"
#include "file_metadata.h"
#include "process_path.h"
#include "boottime.h"
#include "boot_id.h"
#include "run_dir.h"
#include "file_lock.h"
#include "mmap_limit.h"
#include "machine_id.h"
#include "process_memory.h"
#include "dir_size.h"

// this includes windows.h to the whole of netdata
// so various conflicts arise
// #include "windows-wmi/windows-wmi.h"

// =====================================================================================================================
// common defs for Apple/FreeBSD/Linux

extern const char *os_type;

extern unsigned int system_hz;
void os_get_system_HZ(void);

// The OS temporary directory, without a trailing slash: TMPDIR/TMP/TEMP or /tmp on Unix,
// GetTempPath() on Windows (P_tmpdir is the drive root on UCRT64). False if it cannot be determined.
bool os_tmpdir(char *dst, size_t dst_size);

// Forward declaration needed because this header uses strncpyz() before inlined.h is included.
static char *strncpyz(char *dst, const char *src, size_t dst_size_minus_1);

#if defined(OS_WINDOWS)
#define OS_WINDOWS_PATH_TRANSLATION_MAX 8191
// On UCRT64, package-relative POSIX paths resolve below the detected install prefix
// (NETDATA_WINDOWS_PATH_PREFIX when detection fails).
char *os_translate_path(char *dst, const char *src, size_t dst_size);
char *os_translate_msys_to_windows_path(const char *src);
// Returns newly allocated UTF-16 storage for Win32 wide-character APIs; caller must freez().
wchar_t *os_translate_msys_to_windows_pathW(const char *src);
// Open a file without following Windows reparse points (the Windows equivalent
// of POSIX O_NOFOLLOW). The returned descriptor uses the CRT open semantics.
int nd_open_no_follow(const char *path, int flags, int mode);
// POSIX-style rename semantics, including replacement of an existing target.
int os_rename(const char *oldpath, const char *newpath);
int os_windows_path_translation_unittest(void);
// Returns newly allocated POSIX-style storage; caller must free.
char *os_translate_windows_to_msys_path(const char *src);
#else
static inline int os_rename(const char *oldpath, const char *newpath) {
    return rename(oldpath, newpath);
}

// No translation needed on non-Windows; copy src into dst for consistent semantics.
static inline char *os_translate_path(char *dst, const char *src, size_t dst_size) {
    if (!dst || !dst_size)
        return dst;
    if (!src) {
        dst[0] = '\0';
        return dst;
    }
    strncpyz(dst, src, dst_size - 1);
    return dst;
}
static inline char *os_translate_windows_to_msys_path(const char *src) {
    return strdupz(src ? src : "");
}
#endif

#endif //NETDATA_OS_H
