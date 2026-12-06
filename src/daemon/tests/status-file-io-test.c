// SPDX-License-Identifier: GPL-3.0-or-later

// Where the daemon state files (status, shutdown progress, crash dedup) are loaded from, saved to and removed from:
// only the configured lib and cache directories, never shared directories such as /tmp or the working directory.

#include "daemon/status-file-io.h"

#include <utime.h>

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
    remove_file("/tmp");
    remove_file(".");
}

static bool load_cb(const char *path, void *data) {
    char *loaded = data;
    FILE *fp = fopen(path, "r");
    if(!fp)
        return false;
    size_t n = fread(loaded, 1, 255, fp);
    loaded[n] = '\0';
    fclose(fp);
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
    CHECK(!exists(cache), "the stale cache copy was not removed after a lib save");

    // every filename gets its own cleanup, not only the first one saved by the process
    char first_name[sizeof(filename)];
    strncpyz(first_name, filename, sizeof(first_name) - 1);
    snprintfz(filename, sizeof(filename), "%s-other", first_name);
    reset();
    use_dirs(missing, cache);
    CHECK(status_file_io_save(filename, "third", 5, false, true), "saving a second filename to the cache failed");
    use_dirs(lib, cache);
    // unsynced save (the shutdown progress file): the stale cache copy goes too
    CHECK(status_file_io_save(filename, "fourth", 6, false, false), "saving a second filename to lib failed");
    CHECK(!exists(cache), "the stale cache copy of a second filename was not removed");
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
              "the cache copy was removed although the lib directory was not synced: cache holds '%s'", content);
    }
    chmod(lib, 0700);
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

int main(void) {
    snprintfz(root, sizeof(root), "/tmp/status-file-io-test-XXXXXX");
    if(!mkdtemp(root)) {
        fprintf(stderr, "cannot create a temporary directory: %s\n", strerror(errno));
        return 2;
    }
    snprintfz(lib, sizeof(lib), "%s/lib", root);
    snprintfz(cache, sizeof(cache), "%s/cache", root);
    if(mkdir(lib, 0700) != 0 || mkdir(cache, 0700) != 0) {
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
    test_save_never_writes_shared_dirs();
    test_save_keeps_file_when_cache_aliases_lib();
    test_remove_touches_only_lib_and_cache();

    reset();
    rmdir(lib);
    rmdir(cache);
    rmdir(root);

    if(failures) {
        fprintf(stderr, "%d check(s) failed\n", failures);
        return 1;
    }

    printf("all status file location checks passed\n");
    return 0;
}
