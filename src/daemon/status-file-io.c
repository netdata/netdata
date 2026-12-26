// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "status-file-io.h"

// Where the daemon state files (status, shutdown progress, crash dedup) live:
//
// 1. the lib directory;
// 2. the cache directory, when the lib directory cannot be written;
// 3. /tmp, when neither can be written (Linux only), so that the machine GUID, the dedup table and the disk-full or
//    read-only causes of the last exit survive. Other accounts can create files there, so a copy in /tmp is used only
//    when it can only have been written by this agent: see status_file_io_init() and status_file_io_open().
//
// Loads take the newest eligible copy (ties: the lower tier number wins). Never add other shared directories (/run,
// the working directory) without the same checks.

#define STATUS_FILE_IO_SHARED_DIR "/tmp"
#define STATUS_FILE_IO_MAX_SIZE (64 * 1024)

// Set once by status_file_io_init(), before any save; read by the signal-safe save path.
static struct {
    bool enabled;
    char dir[FILENAME_MAX];
    uid_t uid;      // the account the agent runs as (after become_daemon())
    gid_t gid;
} shared = { 0 };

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

static int status_file_io_open(const char *path, bool in_shared_dir, struct stat *st) {
    // Used by the non-signal load path. Returns a descriptor of an eligible copy, or -1. Every check is made on the
    // opened file itself, so the copy that passed them is the one that is read.

    int flags = O_RDONLY | O_NONBLOCK;
#ifdef O_NOFOLLOW
    flags |= O_NOFOLLOW;
#endif
#ifdef O_CLOEXEC
    flags |= O_CLOEXEC;
#endif

    int fd = open(path, flags);
    if(fd == -1)
        return -1;

    // Skip empty copies (a power loss can leave one), so that they do not hide an older valid copy.
    bool eligible = fstat(fd, st) == 0 && S_ISREG(st->st_mode) &&
                    st->st_size > 0 && st->st_size <= STATUS_FILE_IO_MAX_SIZE;

    // A copy in the shared directory must have been written by this agent: owned by root or the agent's account,
    // with no group or other permission bits (with those clear, no POSIX ACL entry can grant another account write
    // access) and no other name (a hard link made by another account to an old copy).
    if(eligible && in_shared_dir)
        eligible = st->st_nlink == 1 && (st->st_uid == 0 || st->st_uid == shared.uid) && !(st->st_mode & 077);

    if(!eligible) {
        close(fd);
        return -1;
    }

    return fd;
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

#if defined(OS_LINUX)
static bool status_file_io_same_dir(const char *a, const char *b) {
    // Used at init only. True when both exist and are the same directory.
    struct stat sa, sb;
    if(!a || !*a || !b || !*b || stat(a, &sa) != 0 || stat(b, &sb) != 0)
        return false;

    return sa.st_dev == sb.st_dev && sa.st_ino == sb.st_ino;
}
#endif

#if defined(OS_WINDOWS)
#define STATUS_FILE_IO_CAN_SYNC_DIRS false
#else
#define STATUS_FILE_IO_CAN_SYNC_DIRS true
#endif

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

static int status_file_io_open_superseded_copy(const char *directory, const char *filename, bool in_shared_dir) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // A copy in the cache or the shared directory exists only after a save to a preferred directory failed; a later
    // save there supersedes it. Left in place, a clock step back or a lost newer copy would bring the old record back.
    // It is not removed by name: a concurrent save (a crash save from another thread) can publish a newer copy under
    // that name between a check and the unlink, and in the shared directory another account can create a file there.
    // Instead, the copy is opened BEFORE the newer copy is published, checked through the descriptor (a regular,
    // non-empty file with no other name; in the shared directory also owned by the account the agent runs as), and
    // emptied by status_file_io_empty_superseded_copies(): the loader skips empty copies. A copy published meanwhile
    // is a different file. Best effort.
    char path[FILENAME_MAX];
    if(!status_file_io_path(directory, filename, path, sizeof(path)))
        return -1;

    int flags = O_WRONLY | O_NONBLOCK;
#ifdef O_NOFOLLOW
    flags |= O_NOFOLLOW;
#endif
#ifdef O_CLOEXEC
    flags |= O_CLOEXEC;
#endif
    int fd = open(path, flags);
    if(fd == -1)
        return -1;

    struct stat st;
    if(fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_size == 0 || st.st_nlink != 1 ||
        (in_shared_dir && st.st_uid != shared.uid)) {
        close(fd);
        return -1;
    }

    return fd;
}

static void status_file_io_close(int fd) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    if(fd != -1)
        close(fd);
}

static void status_file_io_empty_superseded_copies(int cache_fd, int shared_fd, const char *saved_dir, bool sync_file) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // For synced saves, only after the directory holding the new copy was synced (on separate filesystems the
    // emptying could otherwise reach the disk before the rename), and the emptying is synced too. Where the directory
    // cannot be synced (Windows), the old copies stay and lose on their time.
    if(cache_fd == -1 && shared_fd == -1)
        return;

    bool empty = !sync_file || status_file_io_sync_dir(saved_dir);
    int fds[] = { cache_fd, shared_fd };
    for(size_t i = 0; i < _countof(fds); i++) {
        if(fds[i] == -1)
            continue;

        if(empty && ftruncate(fds[i], 0) == 0 && sync_file && fsync(fds[i]) != 0) {
            // nothing else to do: the newer copy still wins the next load
        }

        close(fds[i]);
    }
}

static int status_file_io_open_superseded_shared_copy(const char *filename) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    return shared.enabled ? status_file_io_open_superseded_copy(shared.dir, filename, true) : -1;
}

void status_file_io_remove(const char *filename) {
    // Removes empty copies too: the loader skips them, a power loss can leave them.
    // A copy in the shared directory is emptied, not removed (see status_file_io_open_superseded_copy()).
    status_file_io_unlink(netdata_configured_varlib_dir, filename);
    status_file_io_unlink(netdata_configured_cache_dir, filename);
    status_file_io_empty_superseded_copies(-1, status_file_io_open_superseded_shared_copy(filename), NULL, false);
    errno_clear();
}

bool status_file_io_shared_dir_valid(const struct stat *st, uint32_t fs_type) {
    // The directory entry itself (lstat(), so not a symlink) must be root-owned, sticky and writable by everyone,
    // like /tmp: there only the owner of an entry, or root, can remove or replace it.
    if(!S_ISDIR(st->st_mode) || st->st_uid != 0 || !(st->st_mode & S_ISVTX) || !(st->st_mode & S_IWOTH))
        return false;

    // Only filesystems whose access control is the mode bits plus POSIX ACLs. Others (NFSv4, SMB, FUSE) can grant
    // another account access that the mode bits do not show.
    switch(fs_type) {
        case 0x01021994: // TMPFS_MAGIC
        case 0xEF53:     // EXT2/EXT3/EXT4_SUPER_MAGIC
        case 0x58465342: // XFS_SUPER_MAGIC
        case 0x9123683E: // BTRFS_SUPER_MAGIC
            return true;

        default:
            return false;
    }
}

void status_file_io_set_shared_dir(const char *directory, uid_t uid, gid_t gid) {
    shared.enabled = false;
    if(!directory || !*directory || strlen(directory) >= sizeof(shared.dir))
        return;

    strncpyz(shared.dir, directory, sizeof(shared.dir) - 1);
    shared.uid = uid;
    shared.gid = gid;
    shared.enabled = true;
}

void status_file_io_init(const char *user) {
    // Call before any load or save, with the same user become_daemon() will switch to.

    shared.enabled = false;

#if defined(OS_LINUX)
    uid_t uid;
    gid_t gid;
    if(geteuid() == 0) {
        if(user && *user) {
            struct passwd *pw = getpwnam(user);
            if(!pw) {
                nd_log(NDLS_DAEMON, NDLP_INFO,
                       "STATUS FILE: cannot find user '%s', the " STATUS_FILE_IO_SHARED_DIR " fallback is disabled", user);
                return;
            }
            uid = pw->pw_uid;
            gid = pw->pw_gid;
        }
        else {
            // the agent keeps running as root
            uid = 0;
            gid = 0;
        }
    }
    else {
        uid = geteuid();
        gid = getegid();
    }

    struct stat st;
    struct statfs sfs;
    if(lstat(STATUS_FILE_IO_SHARED_DIR, &st) != 0 || statfs(STATUS_FILE_IO_SHARED_DIR, &sfs) != 0) {
        nd_log(NDLS_DAEMON, NDLP_INFO,
               "STATUS FILE: cannot examine " STATUS_FILE_IO_SHARED_DIR ", the fallback there is disabled");
        return;
    }

    // Check the directory properties first (passing an accepted filesystem type, so only they decide), then the
    // actual filesystem type, so that the log says which check failed.
    if(!status_file_io_shared_dir_valid(&st, 0x01021994 /* TMPFS_MAGIC */)) {
        nd_log(NDLS_DAEMON, NDLP_INFO,
               "STATUS FILE: " STATUS_FILE_IO_SHARED_DIR " is not a root-owned, sticky, world-writable directory, "
               "the fallback there is disabled");
        return;
    }

    if(!status_file_io_shared_dir_valid(&st, (uint32_t)sfs.f_type)) {
        nd_log(NDLS_DAEMON, NDLP_INFO,
               "STATUS FILE: " STATUS_FILE_IO_SHARED_DIR " is on a filesystem of type 0x%lx, not tmpfs, ext2/3/4, xfs "
               "or btrfs, the fallback there is disabled",
               (unsigned long)(uint32_t)sfs.f_type);
        return;
    }

    // Copies in lib and cache are trusted without the shared directory checks: never give them a second name.
    if(status_file_io_same_dir(STATUS_FILE_IO_SHARED_DIR, netdata_configured_varlib_dir) ||
        status_file_io_same_dir(STATUS_FILE_IO_SHARED_DIR, netdata_configured_cache_dir))
        return;

    status_file_io_set_shared_dir(STATUS_FILE_IO_SHARED_DIR, uid, gid);
#else
    (void)user;
#endif
}

bool status_file_io_load(const char *filename, bool (*cb)(const char *, size_t, void *), void *data, bool log) {
    // Do not call this from signal handlers; it allocates and may log.

    const char *dirs[] = {
        netdata_configured_varlib_dir,
        netdata_configured_cache_dir,
        shared.enabled ? shared.dir : NULL,
    };

    // Only the newest eligible copy is parsed; on equal times the earlier directory wins. Compare the sub-second
    // part too: a crash save can fall back to a later tier within a second of a save to an earlier one.
    int newest = -1;
    time_t newest_sec = 0;
    long newest_nsec = 0;
    off_t newest_size = 0;
    for(size_t i = 0; i < _countof(dirs); i++) {
        char path[FILENAME_MAX];
        struct stat st;
        if(!status_file_io_path(dirs[i], filename, path, sizeof(path)))
            continue;

        int fd = status_file_io_open(path, i == 2, &st);
        if(fd == -1)
            continue;

        time_t sec = STAT_GET_MTIME_SEC(st);
        long nsec = (long)STAT_GET_MTIME_NSEC(st);
        if(newest == -1 || sec > newest_sec || (sec == newest_sec && nsec > newest_nsec)) {
            if(newest != -1)
                close(newest);
            newest = fd;
            newest_sec = sec;
            newest_nsec = nsec;
            newest_size = st.st_size;
        }
        else
            close(fd);
    }

    bool loaded = false;
    if(newest != -1) {
        // read one byte more than fstat() reported: only a complete copy of the expected size is used
        char *buf = mallocz(STATUS_FILE_IO_MAX_SIZE + 1);
        size_t len = 0;
        bool failed = false;
        while(len <= STATUS_FILE_IO_MAX_SIZE) {
            ssize_t r = read(newest, buf + len, STATUS_FILE_IO_MAX_SIZE + 1 - len);
            if(r > 0)
                len += r;
            else if(r == 0)
                break;
            else if(errno != EINTR) {
                failed = true;
                break;
            }
        }
        close(newest);

        if(!failed && len == (size_t)newest_size)
            loaded = cb(buf, len, data);

        freez(buf);
    }

    if(!loaded && log)
        nd_log(NDLS_DAEMON, NDLP_ERR, "Cannot find a status file in any location");

    return loaded;
}

static bool status_file_io_save_this(const char *directory, const char *filename, const uint8_t *data, size_t size, bool sync_file, bool in_shared_dir) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // Linux: https://man7.org/linux/man-pages/man7/signal-safety.7.html
    // memcpy(), strlen(), lstat(), open(), fstat(), ftruncate(), write(), fsync(), close(), fchmod(), rename(), unlink()

    // MacOS: https://developer.apple.com/library/archive/documentation/System/Conceptual/ManPages_iPhoneOS/man2/sigaction.2.html#//apple_ref/doc/man/2/sigaction
    // lstat(), open(), fstat(), ftruncate(), write(), fsync(), close(), rename(), unlink()
    // does not explicitly mention fchmod, memcpy(), and strlen(), but they are safe

    // geteuid() and fchown() are async-signal-safe on both

    if(!directory || !*directory)
        return false;

    // In the shared directory, write only as root or as the agent's account: a copy owned by anyone else is ignored
    // by the loader.
    if(in_shared_dir && geteuid() != 0 && geteuid() != shared.uid)
        return false;

    char final[FILENAME_MAX];
    char temp[FILENAME_MAX];
    char tid_str[UINT64_MAX_LENGTH];

    size_t dir_len = strlen(directory);
    size_t fil_len = strlen(filename);

    if (dir_len + 1 + fil_len >= sizeof(final))
        return false; // cannot fit the filename

    // create the filename
    size_t final_len = 0;
    memcpy(&final[final_len], directory, dir_len); final_len += dir_len;
    final[final_len] = '/'; final_len++;
    memcpy(&final[final_len], filename, fil_len); final_len += fil_len;
    final[final_len] = '\0';

    // Reuse a regular temporary file left by an interrupted save; create absent names exclusively. In the shared
    // directory never reuse a name (another account may have created it): try the next number a few times, so that
    // a temporary file an earlier run left behind does not fail the save.
    struct stat before;
    bool reuse;
    int fd = -1;
    for(size_t attempt = 1; ; attempt++) {
        print_uint64(tid_str, __atomic_add_fetch(&status_file_io_tmp_attempt_counter, 1, __ATOMIC_RELAXED));
        size_t tid_len = strlen(tid_str);
        if (final_len + 1 + tid_len + 1 > sizeof(temp))
            return false; // cannot fit the temporary filename

        memcpy(temp, final, final_len);
        temp[final_len] = '-';
        memcpy(&temp[final_len + 1], tid_str, tid_len);
        temp[final_len + 1 + tid_len] = '\0';

        reuse = lstat(temp, &before) == 0;
        if(!reuse && errno != ENOENT)
            return false;

        if(reuse && !in_shared_dir && !S_ISREG(before.st_mode))
            return false;

        if(!reuse || !in_shared_dir) {
            int flags = O_WRONLY | O_NONBLOCK;
#ifdef O_NOFOLLOW
            flags |= O_NOFOLLOW;
#endif
            if(!reuse)
                flags |= O_CREAT | O_EXCL;

            fd = open(temp, flags, in_shared_dir ? 0600 : 0664);
            if(fd != -1)
                break;

            if(!in_shared_dir || errno != EEXIST)
                return false;
        }

        if(attempt >= 8)
            return false;
    }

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

    // In the shared directory, give the file to the agent's account (when saving as root) and clear the group and
    // other permission bits (the umask may not), before writing any data.
    if(in_shared_dir &&
        ((geteuid() == 0 && fchown(fd, shared.uid, shared.gid) != 0) || fchmod(fd, 0600) != 0)) {
        close(fd);
        unlink(temp);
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
    if (!in_shared_dir && fchmod(fd, 0664) != 0) {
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

    // Open the copies a lib save supersedes before publishing it (see status_file_io_open_superseded_copy()). Never
    // the cache copy when the cache is the lib directory: that is the file being replaced.
    // Not for a synced save where directories cannot be synced: it would never be emptied.
    int cache_fd = -1;
    if((!sync_file || STATUS_FILE_IO_CAN_SYNC_DIRS) &&
        status_file_io_distinct_dirs(netdata_configured_varlib_dir, netdata_configured_cache_dir))
        cache_fd = status_file_io_open_superseded_copy(netdata_configured_cache_dir, filename, false);
    int shared_fd = status_file_io_open_superseded_shared_copy(filename);

    bool lib_saved = status_file_io_save_this(netdata_configured_varlib_dir, filename, data, size, sync_file, false);
    if(!lib_saved && (errno == EMFILE || errno == ENFILE) && (cache_fd != -1 || shared_fd != -1)) {
        // the save has priority over the cleanup: release its descriptors and try once more
        status_file_io_close(cache_fd);
        status_file_io_close(shared_fd);
        cache_fd = shared_fd = -1;
        lib_saved = status_file_io_save_this(netdata_configured_varlib_dir, filename, data, size, sync_file, false);
    }

    if (lib_saved) {
        status_file_io_empty_superseded_copies(cache_fd, shared_fd, netdata_configured_varlib_dir, sync_file);
        errno_clear();
        saved = true;
    }
    else {
        if(log)
            nd_log(NDLS_DAEMON, NDLP_DEBUG, "Failed to save status file in primary directory %s",
                   netdata_configured_varlib_dir);

        // the save has priority over the cleanup: release a descriptor before each fallback needs one
        status_file_io_close(cache_fd);
        if (status_file_io_save_this(netdata_configured_cache_dir, filename, data, size, sync_file, false)) {
            if(log)
                nd_log(NDLS_DAEMON, NDLP_DEBUG, "Saved status file in fallback %s", netdata_configured_cache_dir);

            status_file_io_empty_superseded_copies(-1, shared_fd, netdata_configured_cache_dir, sync_file);
            saved = true;
        }
        else {
            status_file_io_close(shared_fd);
            if (shared.enabled && status_file_io_save_this(shared.dir, filename, data, size, sync_file, true)) {
                if(log)
                    nd_log(NDLS_DAEMON, NDLP_DEBUG, "Saved status file in fallback %s", shared.dir);

                saved = true;
            }
        }
    }

    if (!saved && log)
        nd_log(NDLS_DAEMON, NDLP_ERR, "Failed to save status file in any location");

    return saved;
}
