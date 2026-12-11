// SPDX-License-Identifier: GPL-3.0-or-later

// Where the daemon state files (status, shutdown progress, crash dedup) are loaded from, saved to and removed from:
// the configured lib and cache directories and, as a last resort, a shared directory (/tmp) where only copies this
// agent can have written are used. Never the working directory.

#include "daemon/status-file-io.h"

#include <utime.h>
#include <sys/resource.h>

static int failures = 0;

#define CHECK(cond, ...) do {                                          \
    if(!(cond)) {                                                      \
        failures++;                                                    \
        fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__);           \
        fprintf(stderr, __VA_ARGS__);                                  \
        fprintf(stderr, "\n");                                         \
    }                                                                  \
} while(0)

static char root[FILENAME_MAX];
static char lib[FILENAME_MAX];
static char cache[FILENAME_MAX];
static char shared_dir[FILENAME_MAX];
static char filename[128];

static void path_of(char *dst, size_t size, const char *dir, const char *name) {
    snprintfz(dst, size, "%s/%s", dir, name);
}

static void write_file(const char *dir, const char *content, time_t mtime) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    // some of these files go into the shared /tmp: never follow or reuse an existing name there
    unlink(path);
    int fd = open(path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0600);
    if(fd == -1) {
        fprintf(stderr, "cannot create '%s': %s\n", path, strerror(errno));
        exit(2);
    }
    size_t len = strlen(content);
    if(write(fd, content, len) != (ssize_t)len) {
        fprintf(stderr, "cannot write '%s': %s\n", path, strerror(errno));
        exit(2);
    }
    close(fd);

    struct utimbuf t = { .actime = mtime, .modtime = mtime };
    if(utime(path, &t) != 0) {
        fprintf(stderr, "cannot set the time of '%s': %s\n", path, strerror(errno));
        exit(2);
    }
}

static bool exists(const char *dir) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    return access(path, F_OK) == 0;
}

static void remove_file(const char *dir) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    unlink(path);
}

static void read_file(const char *dir, char *dst, size_t size) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    dst[0] = '\0';
    FILE *fp = fopen(path, "r");
    if(!fp)
        return;
    size_t n = fread(dst, 1, size - 1, fp);
    dst[n] = '\0';
    fclose(fp);
}

static void reset(void) {
    remove_file(lib);
    remove_file(cache);
    remove_file(shared_dir);
    remove_file("/tmp");
    remove_file(".");
}

static bool load_cb(const char *contents, size_t len, void *data) {
    char *loaded = data;
    if(len > 255)
        len = 255;
    memcpy(loaded, contents, len);
    loaded[len] = '\0';
    return true;
}

static const char *load(void) {
    static char loaded[256];
    loaded[0] = '\0';
    if(!status_file_io_load(filename, load_cb, loaded, false))
        return "(none)";
    return loaded;
}

static void use_dirs(const char *varlib_dir, const char *cache_dir) {
    netdata_configured_varlib_dir = varlib_dir;
    netdata_configured_cache_dir = cache_dir;
}

static void file_mode(const char *dir, mode_t mode) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    if(chmod(path, mode) != 0) {
        fprintf(stderr, "cannot change the mode of '%s': %s\n", path, strerror(errno));
        exit(2);
    }
}

static void set_mtime_ns(const char *dir, time_t sec, long nsec) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    struct timespec t[2] = { { .tv_sec = sec, .tv_nsec = nsec }, { .tv_sec = sec, .tv_nsec = nsec } };
    if(utimensat(AT_FDCWD, path, t, AT_SYMLINK_NOFOLLOW) != 0) {
        fprintf(stderr, "cannot set the time of '%s': %s\n", path, strerror(errno));
        exit(2);
    }
}

static struct stat file_stat(const char *dir) {
    char path[FILENAME_MAX];
    path_of(path, sizeof(path), dir, filename);
    struct stat st = { 0 };
    if(lstat(path, &st) != 0)
        st.st_mode = 0;
    return st;
}

static void test_load_ignores_shared_dirs(void) {
    time_t now = time(NULL);
    reset();
    use_dirs(lib, cache);

    write_file(lib, "lib", now - 100);
    write_file("/tmp", "tmp", now + 86400);
    write_file(".", "cwd", now + 86400);

    const char *got = load();
    CHECK(strcmp(got, "lib") == 0, "a newer copy in /tmp or the working directory was loaded: got '%s'", got);

    remove_file(lib);
    got = load();
    CHECK(strcmp(got, "(none)") == 0, "with no lib or cache copy, a shared copy was loaded: got '%s'", got);
}

static void test_load_newest_of_lib_and_cache(void) {
    time_t now = time(NULL);
    reset();
    use_dirs(lib, cache);

    write_file(lib, "lib", now - 100);
    write_file(cache, "cache", now - 10);
    const char *got = load();
    CHECK(strcmp(got, "cache") == 0, "the newer cache copy was not loaded: got '%s'", got);

    write_file(lib, "lib", now - 10);
    got = load();
    CHECK(strcmp(got, "lib") == 0, "on equal times the lib copy must win: got '%s'", got);

    use_dirs(lib, "");
    write_file(cache, "cache", now);
    got = load();
    CHECK(strcmp(got, "lib") == 0, "an empty cache setting must be skipped: got '%s'", got);
}

static void test_save_falls_back_to_cache_and_recovers(void) {
    char missing[FILENAME_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", root);
    char content[256];

    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "first", 5, false, true), "saving to the cache fallback failed");
    read_file(cache, content, sizeof(content));
    CHECK(strcmp(content, "first") == 0, "the cache fallback holds '%s'", content);

    use_dirs(lib, cache);
    CHECK(status_file_io_save(filename, "second", 6, false, true), "saving to lib failed");
    read_file(lib, content, sizeof(content));
    CHECK(strcmp(content, "second") == 0, "lib holds '%s'", content);
    // the stale cache copy is emptied through a descriptor opened before the lib save, not removed by name: a
    // crash save publishing a newer cache copy meanwhile must not lose it; the loader skips the empty copy
    struct stat cst = file_stat(cache);
    CHECK(S_ISREG(cst.st_mode) && cst.st_size == 0, "the stale cache copy was not emptied after a lib save");
    const char *loaded = load();
    CHECK(strcmp(loaded, "second") == 0, "after a lib save, the load returned '%s'", loaded);

    // a cache copy with another name (hard link) is left alone: emptying it would empty the other name too
    char linked[FILENAME_MAX];
    snprintfz(linked, sizeof(linked), "%s/linked", root);
    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "linked", 6, false, true), "saving to the cache fallback failed");
    char cache_path[FILENAME_MAX];
    path_of(cache_path, sizeof(cache_path), cache, filename);
    if(link(cache_path, linked) != 0) {
        fprintf(stderr, "cannot link '%s': %s\n", cache_path, strerror(errno));
        exit(2);
    }
    use_dirs(lib, cache);
    CHECK(status_file_io_save(filename, "lib", 3, false, true), "saving to lib failed");
    read_file(cache, content, sizeof(content));
    CHECK(strcmp(content, "linked") == 0, "a hard-linked cache copy was emptied: cache holds '%s'", content);
    unlink(linked);

    // every filename gets its own cleanup, not only the first one saved by the process
    char first_name[sizeof(filename)];
    strncpyz(first_name, filename, sizeof(first_name) - 1);
    snprintfz(filename, sizeof(filename), "%s-other", first_name);
    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "third", 5, false, true), "saving a second filename to the cache failed");
    use_dirs(lib, cache);
    // unsynced save (the shutdown progress file): the stale cache copy is emptied too
    CHECK(status_file_io_save(filename, "fourth", 6, false, false), "saving a second filename to lib failed");
    cst = file_stat(cache);
    CHECK(S_ISREG(cst.st_mode) && cst.st_size == 0, "the stale cache copy of a second filename was not emptied");
    reset();
    strncpyz(filename, first_name, sizeof(filename) - 1);

    // when the lib directory cannot be synced (here: it cannot be opened for reading), a synced save keeps the
    // cache copy: it may be the only durable copy until the lib directory reaches the disk
    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "fifth", 5, false, true), "saving to the cache fallback failed");
    use_dirs(lib, cache);
    if(chmod(lib, 0300) != 0) {
        fprintf(stderr, "cannot change the mode of '%s': %s\n", lib, strerror(errno));
        exit(2);
    }
    if(geteuid() != 0) {
        CHECK(status_file_io_save(filename, "sixth", 5, false, true), "saving to lib failed");
        read_file(lib, content, sizeof(content));
        CHECK(strcmp(content, "sixth") == 0, "lib holds '%s'", content);
        read_file(cache, content, sizeof(content));
        CHECK(strcmp(content, "fifth") == 0,
              "the cache copy was emptied although the lib directory was not synced: cache holds '%s'", content);
    }
    chmod(lib, 0700);
    reset();
}

static void test_save_survives_last_descriptor(void) {
    // Holding the superseded cache copy open must not cost the lib save its descriptor: with one free slot left,
    // the cache copy takes it, the lib temporary file cannot be opened (EMFILE), and the save must still land in lib.
    char missing[FILENAME_MAX], content[256];
    snprintfz(missing, sizeof(missing), "%s/missing", root);

    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "stale", 5, false, true), "saving to the cache fallback failed");
    use_dirs(lib, cache);

    struct rlimit saved_limit;
    int lowest = dup(0);
    if(lowest == -1 || getrlimit(RLIMIT_NOFILE, &saved_limit) != 0) {
        fprintf(stderr, "cannot prepare the descriptor limit: %s\n", strerror(errno));
        exit(2);
    }
    close(lowest);

    struct rlimit tight = saved_limit;
    tight.rlim_cur = (rlim_t)lowest + 1; // only the lowest free descriptor can be opened
    if(setrlimit(RLIMIT_NOFILE, &tight) != 0) {
        fprintf(stderr, "cannot set the descriptor limit: %s\n", strerror(errno));
        exit(2);
    }
    bool saved = status_file_io_save(filename, "fresh", 5, false, false);
    setrlimit(RLIMIT_NOFILE, &saved_limit);

    CHECK(saved, "with one free descriptor, the save failed");
    read_file(lib, content, sizeof(content));
    CHECK(strcmp(content, "fresh") == 0, "with one free descriptor, the save did not go to lib: lib holds '%s'",
          content);
    reset();
}

static void test_save_never_writes_shared_dirs(void) {
    char missing1[FILENAME_MAX], missing2[FILENAME_MAX];
    snprintfz(missing1, sizeof(missing1), "%s/missing1", root);
    snprintfz(missing2, sizeof(missing2), "%s/missing2", root);

    reset();
    use_dirs(missing1, missing2);
    bool saved = status_file_io_save(filename, "data", 4, false, true);
    CHECK(!saved, "a save succeeded with neither lib nor cache writable");
    CHECK(!exists("/tmp"), "a save wrote into /tmp");
    CHECK(!exists("."), "a save wrote into the working directory");
    reset();
}

static void test_save_keeps_file_when_cache_aliases_lib(void) {
    char alias[FILENAME_MAX];
    snprintfz(alias, sizeof(alias), "%s/cache-alias", root);
    unlink(alias);
    if(symlink(lib, alias) != 0) {
        fprintf(stderr, "cannot create the symlink '%s': %s\n", alias, strerror(errno));
        exit(2);
    }

    reset();
    use_dirs(lib, alias);
    CHECK(status_file_io_save(filename, "data", 4, false, true), "saving to lib failed");
    CHECK(exists(lib), "the just-saved file was removed because the cache path is an alias of lib");
    reset();
    unlink(alias);
}

static void test_remove_touches_only_lib_and_cache(void) {
    time_t now = time(NULL);
    reset();
    use_dirs(lib, cache);
    write_file(lib, "lib", now);
    write_file(cache, "cache", now);
    write_file("/tmp", "tmp", now);

    status_file_io_remove(filename);
    CHECK(!exists(lib), "the lib copy was not removed");
    CHECK(!exists(cache), "the cache copy was not removed");
    CHECK(exists("/tmp"), "a copy in /tmp was removed");
    reset();
}

static void test_shared_dir_validation(void) {
    struct {
        const char *name;
        mode_t mode;
        uid_t uid;
        uint32_t fs_type;
        bool valid;
    } cases[] = {
        { "tmpfs /tmp",               S_IFDIR | 01777, 0,    0x01021994, true  },
        { "ext4 /tmp",                S_IFDIR | 01777, 0,    0xEF53,     true  },
        { "xfs /tmp",                 S_IFDIR | 01777, 0,    0x58465342, true  },
        { "btrfs /tmp",               S_IFDIR | 01777, 0,    0x9123683E, true  },
        { "a symlink",                S_IFLNK | 0777,  0,    0x01021994, false },
        { "not owned by root",        S_IFDIR | 01777, 1000, 0x01021994, false },
        { "not sticky",               S_IFDIR | 0777,  0,    0x01021994, false },
        { "not writable by everyone", S_IFDIR | 01755, 0,    0x01021994, false },
        { "nfs",                      S_IFDIR | 01777, 0,    0x6969,     false },
        { "fuse",                     S_IFDIR | 01777, 0,    0x65735546, false },
    };

    for(size_t i = 0; i < _countof(cases); i++) {
        struct stat st = { 0 };
        st.st_mode = cases[i].mode;
        st.st_uid = cases[i].uid;
        bool valid = status_file_io_shared_dir_valid(&st, cases[i].fs_type);
        CHECK(valid == cases[i].valid, "shared directory check for %s: got %d", cases[i].name, valid);
    }
}

static void test_shared_dir_load(void) {
    time_t now = time(NULL);
    char missing[FILENAME_MAX], link_path[FILENAME_MAX], path[FILENAME_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", root);
    snprintfz(link_path, sizeof(link_path), "%s/hardlink", root);
    path_of(path, sizeof(path), shared_dir, filename);

    reset();
    use_dirs(missing, "");
    status_file_io_set_shared_dir(shared_dir, geteuid(), getegid());

    write_file(shared_dir, "shared", now);
    const char *got = load();
    CHECK(strcmp(got, "shared") == 0, "an eligible shared copy was not loaded: got '%s'", got);

    file_mode(shared_dir, 0640);
    got = load();
    CHECK(strcmp(got, "(none)") == 0, "a shared copy with group permissions was loaded: got '%s'", got);
    file_mode(shared_dir, 0600);

    if(link(path, link_path) != 0) {
        fprintf(stderr, "cannot create the hard link '%s': %s\n", link_path, strerror(errno));
        exit(2);
    }
    got = load();
    CHECK(strcmp(got, "(none)") == 0, "a hard-linked shared copy was loaded: got '%s'", got);
    unlink(link_path);

    // the owner must be root or the agent's account
    if(geteuid() != 0) {
        status_file_io_set_shared_dir(shared_dir, geteuid() + 1, getegid());
        got = load();
        CHECK(strcmp(got, "(none)") == 0, "a shared copy owned by another account was loaded: got '%s'", got);
        status_file_io_set_shared_dir(shared_dir, geteuid(), getegid());
    }

    // a symlink is never followed
    char target[FILENAME_MAX];
    snprintfz(target, sizeof(target), "%s/target", root);
    if(rename(path, target) != 0 || symlink(target, path) != 0) {
        fprintf(stderr, "cannot replace '%s' with a symlink: %s\n", path, strerror(errno));
        exit(2);
    }
    got = load();
    CHECK(strcmp(got, "(none)") == 0, "a symlinked shared copy was loaded: got '%s'", got);
    unlink(path);
    unlink(target);

    // the newest eligible copy wins; equal times: lib first; an empty copy does not hide an older valid one
    use_dirs(lib, cache);
    write_file(lib, "lib", now - 100);
    write_file(shared_dir, "shared", now - 10);
    got = load();
    CHECK(strcmp(got, "shared") == 0, "the newer shared copy was not loaded: got '%s'", got);

    write_file(lib, "lib", now - 10);
    got = load();
    CHECK(strcmp(got, "lib") == 0, "on equal times the lib copy must win: got '%s'", got);

    // within the same second, the later save wins
    set_mtime_ns(lib, now - 10, 100000000);
    set_mtime_ns(shared_dir, now - 10, 200000000);
    got = load();
    struct stat sst = file_stat(shared_dir);
    if(STAT_GET_MTIME_NSEC(sst) == 200000000) // the filesystem keeps sub-second times
        CHECK(strcmp(got, "shared") == 0, "a copy saved later in the same second lost: got '%s'", got);

    write_file(lib, "", now);
    got = load();
    CHECK(strcmp(got, "shared") == 0, "an empty newer lib copy hid the shared copy: got '%s'", got);

    // a copy over the size limit is never read
    remove_file(lib);
    char *big = mallocz(64 * 1024 + 2);
    memset(big, 'x', 64 * 1024 + 1);
    big[64 * 1024 + 1] = '\0';
    write_file(shared_dir, big, now);
    freez(big);
    got = load();
    CHECK(strcmp(got, "(none)") == 0, "a shared copy over 64 KiB was loaded");

    status_file_io_set_shared_dir(NULL, 0, 0);
    reset();
}

static void test_shared_dir_save(void) {
    char missing1[FILENAME_MAX], missing2[FILENAME_MAX], content[256];
    snprintfz(missing1, sizeof(missing1), "%s/missing1", root);
    snprintfz(missing2, sizeof(missing2), "%s/missing2", root);

    // the agent's account: this process, or (as root) another one the file is given to
    uid_t agent_uid = geteuid() == 0 ? 65534 : geteuid();
    gid_t agent_gid = geteuid() == 0 ? 65534 : getegid();

    reset();
    use_dirs(missing1, missing2);
    status_file_io_set_shared_dir(shared_dir, agent_uid, agent_gid);
    CHECK(status_file_io_save(filename, "first", 5, false, true), "saving to the shared directory failed");
    read_file(shared_dir, content, sizeof(content));
    CHECK(strcmp(content, "first") == 0, "the shared copy holds '%s'", content);
    struct stat st = file_stat(shared_dir);
    CHECK(S_ISREG(st.st_mode) && (st.st_mode & 0777) == 0600 && st.st_uid == agent_uid && st.st_nlink == 1,
          "the shared copy has mode %o, owner %u, links %u", (unsigned)(st.st_mode & 07777), (unsigned)st.st_uid,
          (unsigned)st.st_nlink);
    const char *got = load();
    CHECK(strcmp(got, "first") == 0, "the saved shared copy was not loaded back: got '%s'", got);

    // not running as root or the agent's account: nothing is written there
    if(geteuid() != 0) {
        status_file_io_set_shared_dir(shared_dir, geteuid() + 1, getegid());
        CHECK(!status_file_io_save(filename, "second", 6, false, true),
              "a save went to the shared directory under another account");
        status_file_io_set_shared_dir(shared_dir, agent_uid, agent_gid);
    }

    // once lib can be written again it is used, and the shared copy is emptied, not removed
    use_dirs(lib, cache);
    CHECK(status_file_io_save(filename, "third", 5, false, true), "saving to lib failed");
    read_file(lib, content, sizeof(content));
    CHECK(strcmp(content, "third") == 0, "lib holds '%s'", content);
    st = file_stat(shared_dir);
    CHECK(S_ISREG(st.st_mode) && st.st_size == 0, "the superseded shared copy was not emptied (size %lld)",
          (long long)st.st_size);

    // a superseded copy owned by another account is left alone
    if(geteuid() != 0) {
        write_file(shared_dir, "other", time(NULL));
        status_file_io_set_shared_dir(shared_dir, geteuid() + 1, getegid());
        CHECK(status_file_io_save(filename, "fourth", 6, false, true), "saving to lib failed");
        read_file(shared_dir, content, sizeof(content));
        CHECK(strcmp(content, "other") == 0, "a shared copy of another account was changed: '%s'", content);
        status_file_io_set_shared_dir(shared_dir, agent_uid, agent_gid);
    }

    write_file(shared_dir, "fifth", time(NULL));
    if(geteuid() == 0) {
        // only a copy owned by the account the agent runs as is emptied
        status_file_io_remove(filename);
        read_file(shared_dir, content, sizeof(content));
        CHECK(strcmp(content, "fifth") == 0, "a root-owned shared copy was emptied for another agent account");
        char path[FILENAME_MAX];
        path_of(path, sizeof(path), shared_dir, filename);
        if(chown(path, agent_uid, agent_gid) != 0) {
            fprintf(stderr, "cannot change the owner of '%s': %s\n", path, strerror(errno));
            exit(2);
        }
    }
    status_file_io_remove(filename);
    st = file_stat(shared_dir);
    CHECK(S_ISREG(st.st_mode) && st.st_size == 0, "removing the files did not empty the shared copy");

    status_file_io_set_shared_dir(NULL, 0, 0);
    reset();
}

static void test_shared_dir_init(void) {
    // The production setup of the /tmp tier: enabled only when /tmp passes the checks, for the agent's account.
    bool expected = false;
#if defined(OS_LINUX)
    struct stat dst;
    struct statfs sfs;
    expected = lstat("/tmp", &dst) == 0 && statfs("/tmp", &sfs) == 0 &&
               status_file_io_shared_dir_valid(&dst, (uint32_t)sfs.f_type);
#endif

    char missing1[FILENAME_MAX], missing2[FILENAME_MAX];
    snprintfz(missing1, sizeof(missing1), "%s/missing1", root);
    snprintfz(missing2, sizeof(missing2), "%s/missing2", root);

    reset();
    use_dirs(missing1, missing2);
    status_file_io_init(NULL);
    bool saved = status_file_io_save(filename, "init", 4, false, true);
    CHECK(saved == expected, "with /tmp %s, a save with neither lib nor cache writable returned %d",
          expected ? "eligible" : "not eligible", saved);
    if(saved) {
        struct stat st = file_stat("/tmp");
        CHECK((st.st_mode & 0777) == 0600 && st.st_uid == geteuid(), "the /tmp copy has mode %o, owner %u",
              (unsigned)(st.st_mode & 07777), (unsigned)st.st_uid);
        const char *got = load();
        CHECK(strcmp(got, "init") == 0, "the /tmp copy was not loaded back: got '%s'", got);
    }
    reset();

    if(expected && geteuid() == 0) {
        // root hands the file to the account the agent will switch to
        struct passwd *pw = getpwnam("nobody");
        if(pw) {
            status_file_io_init("nobody");
            CHECK(status_file_io_save(filename, "nobody", 6, false, true), "saving to /tmp for 'nobody' failed");
            struct stat st = file_stat("/tmp");
            CHECK(st.st_uid == pw->pw_uid && (st.st_mode & 0777) == 0600,
                  "the /tmp copy saved for 'nobody' has owner %u, mode %o", (unsigned)st.st_uid,
                  (unsigned)(st.st_mode & 07777));
            const char *got = load();
            CHECK(strcmp(got, "nobody") == 0, "the /tmp copy saved for 'nobody' was not loaded: got '%s'", got);
            reset();
        }

        // an account that cannot be resolved disables the tier
        status_file_io_init("netdata-status-file-io-test-no-such-user");
        CHECK(!status_file_io_save(filename, "unknown", 7, false, true),
              "a save went to /tmp although the agent's account is unknown");
        reset();
    }

    status_file_io_set_shared_dir(NULL, 0, 0);
}

int main(void) {
    snprintfz(root, sizeof(root), "/tmp/status-file-io-test-XXXXXX");
    if(!mkdtemp(root)) {
        fprintf(stderr, "cannot create a temporary directory: %s\n", strerror(errno));
        return 2;
    }
    snprintfz(lib, sizeof(lib), "%s/lib", root);
    snprintfz(cache, sizeof(cache), "%s/cache", root);
    snprintfz(shared_dir, sizeof(shared_dir), "%s/shared", root);
    if(mkdir(lib, 0700) != 0 || mkdir(cache, 0700) != 0 || mkdir(shared_dir, 0700) != 0) {
        fprintf(stderr, "cannot create the test directories: %s\n", strerror(errno));
        return 2;
    }
    if(chdir(root) != 0) {
        fprintf(stderr, "cannot enter '%s': %s\n", root, strerror(errno));
        return 2;
    }
    snprintfz(filename, sizeof(filename), "status-file-io-test-%d.json", (int)getpid());

    test_load_ignores_shared_dirs();
    test_load_newest_of_lib_and_cache();
    test_save_falls_back_to_cache_and_recovers();
    test_save_survives_last_descriptor();
    test_save_never_writes_shared_dirs();
    test_save_keeps_file_when_cache_aliases_lib();
    test_remove_touches_only_lib_and_cache();
    test_shared_dir_validation();
    test_shared_dir_load();
    test_shared_dir_save();
    test_shared_dir_init();

    reset();
    rmdir(lib);
    rmdir(cache);
    rmdir(shared_dir);
    rmdir(root);

    if(failures) {
        fprintf(stderr, "%d check(s) failed\n", failures);
        return 1;
    }

    printf("all status file location checks passed\n");
    return 0;
}
