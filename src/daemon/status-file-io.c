// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "status-file-io.h"

// The daemon state files live only in Netdata's own configured directories: the lib directory, and the cache
// directory when the lib directory cannot be written. Never add shared directories (/tmp, /run, the working
// directory): other accounts can create files there, and the loader trusts the newest copy it finds.

// 32 bits: 32-bit targets without 64-bit atomics (ppc32, mips32) must still build
static uint32_t status_file_io_tmp_attempt_counter = 0;

_Static_assert(__atomic_always_lock_free(sizeof(status_file_io_tmp_attempt_counter),
                                         &status_file_io_tmp_attempt_counter),
               "signal-safe status temporary counter must be lock-free");

static bool status_file_io_path(const char *directory, const char *filename, char *dst, size_t dst_size) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    if(!directory || !*directory || !filename || !*filename || !dst || !dst_size)
        return false;

    if(strlen(directory) + 1 + strlen(filename) >= dst_size)
        return false; // never use a truncated path

    size_t len = 0;
    len = strcatz(dst, len, directory, dst_size);
    if(!len || dst[len - 1] != '/')
        len = strcatz(dst, len, "/", dst_size);
    strcatz(dst, len, filename, dst_size);
    return true;
}

static bool status_file_io_check(const char *directory, const char *filename, char *dst, size_t dst_size, time_t *mtime) {
    // Used by the non-signal load path; it may probe filesystem metadata.

    *mtime = 0;
    if(!status_file_io_path(directory, filename, dst, dst_size))
        return false;

    // Get file metadata
    OS_FILE_METADATA metadata = os_get_file_metadata(dst);
    if (!OS_FILE_METADATA_OK(metadata))
        return false;

    *mtime = metadata.modified_time;
    return true;
}

static void status_file_io_unlink(const char *directory, const char *filename) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    char dst[FILENAME_MAX];
    if(status_file_io_path(directory, filename, dst, sizeof(dst)))
        unlink(dst);
}

static bool status_file_io_distinct_dirs(const char *a, const char *b) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // stat() is async-signal-safe on Linux (signal-safety(7)) and macOS (sigaction(2)).
    // Checked at every call: the paths may be relative, and the working directory changes after startup.
    // When in doubt, report them as the same directory, so that a just-saved file is never removed.
    if(!a || !*a || !b || !*b || strcmp(a, b) == 0)
        return false;

    struct stat sa, sb;
    if(stat(a, &sa) != 0 || stat(b, &sb) != 0 || !sa.st_ino || !sb.st_ino)
        return false;

    return sa.st_dev != sb.st_dev || sa.st_ino != sb.st_ino;
}

static bool status_file_io_sync_dir(const char *directory) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

#if defined(OS_WINDOWS)
    // the MSYS2 runtime reports success for fsync() on a directory without flushing anything
    (void)directory;
    return false;
#else
    int flags = O_RDONLY;
#ifdef O_DIRECTORY
    flags |= O_DIRECTORY;
#endif
    int fd = open(directory, flags);
    if(fd == -1)
        return false;

    bool ok = fsync(fd) == 0;
    close(fd);
    return ok;
#endif
}

static void status_file_io_remove_stale_cache_copy(const char *filename, bool sync_file) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // A copy in the cache directory exists only after a save to the lib directory failed; the lib copy just saved
    // replaces it. For synced saves, remove it only after syncing the lib directory, so that the rename of the lib
    // copy is flushed before the unlink: the cache copy may be the only backup of the machine GUID, and on separate
    // filesystems the unlink could otherwise reach the disk first. Where the directory cannot be synced (Windows),
    // the stale copy stays; the newer lib copy wins the next load.
    if(!status_file_io_distinct_dirs(netdata_configured_varlib_dir, netdata_configured_cache_dir))
        return;

    char path[FILENAME_MAX];
    struct stat st;
    if(!status_file_io_path(netdata_configured_cache_dir, filename, path, sizeof(path)) || lstat(path, &st) != 0)
        return;

    if(!sync_file || status_file_io_sync_dir(netdata_configured_varlib_dir))
        unlink(path);
}

void status_file_io_remove(const char *filename) {
    // Removes empty copies too: the loader skips them, a power loss can leave them.
    status_file_io_unlink(netdata_configured_varlib_dir, filename);
    status_file_io_unlink(netdata_configured_cache_dir, filename);
    errno_clear();
}

bool status_file_io_load(const char *filename, bool (*cb)(const char *, void *), void *data, bool log) {
    // Do not call this from signal handlers; it probes filesystem metadata and may log.

    char newest[FILENAME_MAX] = "";
    char current[FILENAME_MAX];
    time_t newest_mtime = 0, current_mtime;

    // The lib directory first: it wins ties
    if(status_file_io_check(netdata_configured_varlib_dir, filename, current, sizeof(current), &current_mtime)) {
        strncpyz(newest, current, sizeof(newest) - 1);
        newest_mtime = current_mtime;
    }

    if(status_file_io_check(netdata_configured_cache_dir, filename, current, sizeof(current), &current_mtime) &&
        (!*newest || current_mtime > newest_mtime)) {
        strncpyz(newest, current, sizeof(newest) - 1);
        newest_mtime = current_mtime;
    }

    // Load the newest file found
    if(*newest && cb(newest, data))
        return true;

    if(log)
        nd_log(NDLS_DAEMON, NDLP_ERR, "Cannot find a status file in any location");

    return false;
}

static bool status_file_io_save_this(const char *directory, const char *filename, const uint8_t *data, size_t size, bool sync_file) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // Linux: https://man7.org/linux/man-pages/man7/signal-safety.7.html
    // memcpy(), strlen(), lstat(), open(), fstat(), ftruncate(), write(), fsync(), close(), fchmod(), rename(), unlink()

    // MacOS: https://developer.apple.com/library/archive/documentation/System/Conceptual/ManPages_iPhoneOS/man2/sigaction.2.html#//apple_ref/doc/man/2/sigaction
    // lstat(), open(), fstat(), ftruncate(), write(), fsync(), close(), rename(), unlink()
    // does not explicitly mention fchmod, memcpy(), and strlen(), but they are safe

    if(!directory || !*directory)
        return false;

    char final[FILENAME_MAX];
    char temp[FILENAME_MAX];
    char tid_str[UINT64_MAX_LENGTH];

    print_uint64(tid_str, __atomic_add_fetch(&status_file_io_tmp_attempt_counter, 1, __ATOMIC_RELAXED));
    size_t dir_len = strlen(directory);
    size_t fil_len = strlen(filename);
    size_t tid_len = strlen(tid_str);

    if (dir_len + 1 + fil_len + 1 + tid_len + 1 >= sizeof(final))
        return false; // cannot fit the filename

    // create the filename
    size_t pos = 0;
    memcpy(&final[pos], directory, dir_len); pos += dir_len;
    final[pos] = '/'; pos++;
    memcpy(&final[pos], filename, fil_len); pos += fil_len;
    final[pos] = '\0';

    // create the temp filename
    memcpy(temp, final, pos);
    temp[pos] = '-'; pos++;
    memcpy(&temp[pos], tid_str, tid_len); pos += tid_len;
    temp[pos] = '\0';

    // Reuse a regular temporary file left by an interrupted save; create absent names exclusively.
    struct stat before;
    bool reuse = lstat(temp, &before) == 0;
    if(reuse && !S_ISREG(before.st_mode))
        return false;

    if(!reuse && errno != ENOENT)
        return false;

    int flags = O_WRONLY | O_NONBLOCK;
#ifdef O_NOFOLLOW
    flags |= O_NOFOLLOW;
#endif
    if(!reuse)
        flags |= O_CREAT | O_EXCL;

    int fd = open(temp, flags, 0664);
    if (fd == -1)
        return false;

    struct stat after;
    if(fstat(fd, &after) != 0 || !S_ISREG(after.st_mode) ||
       (reuse && (before.st_dev != after.st_dev || before.st_ino != after.st_ino))) {
        close(fd);
        return false;
    }

    if(reuse && ftruncate(fd, 0) != 0) {
        close(fd);
        return false;
    }

    /* Write content to file using write() */
    size_t total_written = 0;

    while (total_written < size) {
        ssize_t bytes_written = write(fd, data + total_written, size - total_written);

        if (bytes_written <= 0) {
            if (errno == EINTR)
                continue; /* Retry if interrupted by signal */

            close(fd);
            unlink(temp);  /* Remove the temp file */
            return false;
        }

        total_written += bytes_written;
    }

    /* Fsync to ensure data is written to disk */
    if (sync_file && fsync(fd) == -1) {
        close(fd);
        unlink(temp);
        return false;
    }

    /* Set permissions using chmod() */
    if (fchmod(fd, 0664) != 0) {
        close(fd);
        unlink(temp);
        return false;
    }

    /* Close file */
    if (close(fd) == -1) {
        unlink(temp);
        return false;
    }

    /* Rename temp file to target file */
    if (rename(temp, final) != 0) {
        unlink(temp);
        return false;
    }

    return true;
}

bool status_file_io_save(const char *filename, const void *data, size_t size, bool log, bool sync_file) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // wb should have enough space to hold the JSON content, to avoid any allocations

    bool saved = false;
    if (status_file_io_save_this(netdata_configured_varlib_dir, filename, data, size, sync_file)) {
        status_file_io_remove_stale_cache_copy(filename, sync_file);

        errno_clear();
        saved = true;
    }
    else {
        if(log)
            nd_log(NDLS_DAEMON, NDLP_DEBUG, "Failed to save status file in primary directory %s",
                   netdata_configured_varlib_dir);

        if (status_file_io_save_this(netdata_configured_cache_dir, filename, data, size, sync_file)) {
            if(log)
                nd_log(NDLS_DAEMON, NDLP_DEBUG, "Saved status file in fallback %s", netdata_configured_cache_dir);

            saved = true;
        }
    }

    if (!saved && log)
        nd_log(NDLS_DAEMON, NDLP_ERR, "Failed to save status file in any location");

    return saved;
}
