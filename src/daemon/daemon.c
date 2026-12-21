// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "sentry-native/sentry-native.h"
#include <sched.h>

char *pidfile = NULL;

// Fix ownership of the entries inside an already-opened directory.
// Consumes dir_fd (fdopendir()/closedir() close it); dirname is used for log
// messages only. Everything goes through the descriptor with AT_SYMLINK_NOFOLLOW,
// so a symlinked entry is chowned as the link itself and is never followed to a
// target chosen by whoever can write into the directory.
static void fix_directory_file_permissions_at(int dir_fd, const char *dirname, uid_t uid, gid_t gid, bool recursive)
{
    DIR *dir = fdopendir(dir_fd);
    if (!dir) {
        close(dir_fd);
        return;
    }

    struct dirent *de = NULL;

    while ((de = readdir(dir))) {
        // Skipped without consulting d_type, unlike the tests below: '..' must
        // never be chowned - that would escape into the parent directory - and a
        // filesystem is free to report DT_UNKNOWN for it.
        if (!strcmp(de->d_name, ".") || !strcmp(de->d_name, ".."))
            continue;

        if (de->d_type == DT_REG || recursive) {
            if (fchownat(dirfd(dir), de->d_name, uid, gid, AT_SYMLINK_NOFOLLOW) == -1)
                netdata_log_error("Cannot chown %s '%s/%s' to %u:%u", de->d_type == DT_DIR ? "directory" : "file", dirname, de->d_name, (unsigned int)uid, (unsigned int)gid);
        }

        if (de->d_type == DT_DIR && recursive) {
            int sub_fd = openat(dirfd(dir), de->d_name, O_RDONLY | O_NOFOLLOW | O_DIRECTORY | O_CLOEXEC);
            if (sub_fd != -1) {
                char sub_name[FILENAME_MAX + 1];
                (void) snprintfz(sub_name, FILENAME_MAX, "%s/%s", dirname, de->d_name);
                fix_directory_file_permissions_at(sub_fd, sub_name, uid, gid, recursive);
            }
            else
                netdata_log_error(
                    "Not fixing ownership inside directory '%s/%s': cannot open it without following symlinks",
                    dirname, de->d_name);
        }

        // A symlink is never followed: whoever can write into this directory could
        // have planted it, and we are still root. Reported only in the recursive
        // mode, because that is the only mode whose handling changed: there we now
        // chown the link itself and stop, where we used to chown whatever it
        // pointed at, so the files behind it keep the ownership they had - which is
        // what an operator who relocated a directory with a symlink needs to be
        // told. Relocate with a bind mount, or with the matching option in the
        // [directories] section of netdata.conf, instead.
        // The non-recursive mode only ever chowns regular files, so a symlink was
        // never fixed there and nothing has changed for it. Reporting it anyway
        // means an error per symlink on every single start: the shipped container
        // image points all 7 files in its log directory at /dev/stdout.
        if (recursive && de->d_type == DT_LNK)
            netdata_log_error(
                "Not fixing ownership through symbolic link '%s/%s': its target is left as it is",
                dirname, de->d_name);
    }

    closedir(dir);
}

// Best-effort ownership repair, exactly like before the privilege drop always
// was: failures are logged and startup continues, since netdata may legitimately
// be unable to chown (root-squashed NFS, no CAP_CHOWN, a read-only bind mount)
// and still work fine with the ownership already in place.
static void change_dir_ownership(const char *dir, uid_t uid, gid_t gid, bool recursive) {
    if(!dir || !*dir) return;

    // Opens the directory itself, never a symlink someone else planted at its
    // name: os_open_dir_privileged() follows a final-component symlink only when
    // the directory holding it is ours and writable by no one else. So
    // /var/cache/netdata may still point to another filesystem, while
    // /var/lib/netdata/cloud.d may not - the netdata user can write its parent,
    // and a symlink there would have us chown its target while still root
    int fd = os_open_dir_privileged(dir);
    if (fd == -1) {
        netdata_log_error("Cannot open directory '%s' to fix ownership", dir);
        return;
    }

    if (fchown(fd, uid, gid) == -1)
        netdata_log_error("Cannot chown directory '%s' to %u:%u", dir, (unsigned int)uid, (unsigned int)gid);

    // consumes fd; the entries inside are fixed best-effort even when the
    // top-level chown failed
    fix_directory_file_permissions_at(fd, dir, uid, gid, recursive);
}

static void prepare_required_directories(uid_t uid, gid_t gid) {
    // The run dir needs no ownership guard here: os_run_dir() already refused
    // any directory another account could control, so by this point it is either
    // ours or netdata never got a run dir at all (main() exits in that case).
    change_dir_ownership(os_run_dir(true), uid, gid, false);

    // Ownership is repaired unconditionally, so a changed "run as user" or a
    // recreated netdata account is migrated.
    change_dir_ownership(netdata_configured_cache_dir, uid, gid, true);
    change_dir_ownership(netdata_configured_varlib_dir, uid, gid, false);
    change_dir_ownership(netdata_configured_log_dir, uid, gid, false);
    change_dir_ownership(netdata_configured_cloud_dir, uid, gid, false);

    char filename[FILENAME_MAX + 1];
    snprintfz(filename, FILENAME_MAX, "%s/registry", netdata_configured_varlib_dir);
    change_dir_ownership(filename, uid, gid, false);
}

static int become_user(const char *username, int pid_fd) {
    int am_i_root = (getuid() == 0)?1:0;

    struct passwd *pw = getpwnam(username);
    if(!pw) {
        netdata_log_error("User %s is not present.", username);
        return -1;
    }

    uid_t uid = pw->pw_uid;
    gid_t gid = pw->pw_gid;

    prepare_required_directories(uid, gid);

    // the pidfile is chowned through its still-open descriptor, by
    // chown_open_file(pid_fd) below - never by path, which would follow a symlink

    int ngroups = (int)sysconf(_SC_NGROUPS_MAX);
    gid_t *supplementary_groups = NULL;
    if(ngroups > 0) {
        supplementary_groups = mallocz(sizeof(gid_t) * ngroups);
        if(os_getgrouplist(username, gid, supplementary_groups, &ngroups) == -1) {
            if(am_i_root)
                netdata_log_error("Cannot get supplementary groups of user '%s'.", username);

            ngroups = 0;
        }
    }

    // no unconditional chown of stdout: an inherited stdout file keeps its owner (we keep writing through the open fd)
    nd_log_chown_log_files(uid, gid);
    chown_open_file(STDERR_FILENO, uid, gid);
    chown_open_file(pid_fd, uid, gid);

    if(supplementary_groups && ngroups > 0) {
        if(setgroups((size_t)ngroups, supplementary_groups) == -1) {
            if(am_i_root)
                netdata_log_error("Cannot set supplementary groups for user '%s'", username);
        }
        ngroups = 0;
    }

    if(supplementary_groups)
        freez(supplementary_groups);

#if !defined(FSANITIZE_ADDRESS)
    if(os_setresgid(gid, gid, gid) != 0) {
        netdata_log_error("Cannot switch to user's %s group (gid: %u).", username, gid);
        return -1;
    }

    if(os_setresuid(uid, uid, uid) != 0) {
        netdata_log_error("Cannot switch to user %s (uid: %u).", username, uid);
        return -1;
    }

    if(setgid(gid) != 0) {
        netdata_log_error("Cannot switch to user's %s group (gid: %u).", username, gid);
        return -1;
    }

    if(setegid(gid) != 0) {
        netdata_log_error("Cannot effectively switch to user's %s group (gid: %u).", username, gid);
        return -1;
    }

    if(setuid(uid) != 0) {
        netdata_log_error("Cannot switch to user %s (uid: %u).", username, uid);
        return -1;
    }
    if(seteuid(uid) != 0) {
        netdata_log_error("Cannot effectively switch to user %s (uid: %u).", username, uid);
        return -1;
    }
#else
    fprintf(stderr, "Running with a Sanitizer, skipping setuid/setgid\n");
#endif

    return(0);
}

#ifndef OOM_SCORE_ADJ_MAX
#define OOM_SCORE_ADJ_MAX (1000)
#endif
#ifndef OOM_SCORE_ADJ_MIN
#define OOM_SCORE_ADJ_MIN (-1000)
#endif

static void oom_score_adj(void) {
    char buf[30 + 1];
    long long int old_score, wanted_score = 0, final_score = 0;

    // read the existing score
    if(read_single_signed_number_file("/proc/self/oom_score_adj", &old_score)) {
        netdata_log_error("Out-Of-Memory (OOM) score setting is not supported on this system.");
        return;
    }

    if (old_score != 0)
        wanted_score = old_score;

    // check the environment
    const char *s = getenv("OOMScoreAdjust");
    if(!s || !*s) {
        snprintfz(buf, sizeof(buf) - 1, "%d", (int)wanted_score);
        s = buf;
    }

    // check netdata.conf configuration
    s = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "OOM score", s);
    if(s && *s && (isdigit((uint8_t)*s) || *s == '-' || *s == '+'))
        wanted_score = atoll(s);
    else if(s && !strcmp(s, "keep")) {
        netdata_log_info("Out-Of-Memory (OOM) kept as-is (running with %d)", (int) old_score);
        return;
    }
    else {
        netdata_log_info("Out-Of-Memory (OOM) score not changed due to non-numeric setting: '%s' (running with %d)", s, (int)old_score);
        return;
    }

    if(wanted_score < OOM_SCORE_ADJ_MIN) {
        netdata_log_error("Wanted Out-Of-Memory (OOM) score %d is too small. Using %d", (int)wanted_score, (int)OOM_SCORE_ADJ_MIN);
        wanted_score = OOM_SCORE_ADJ_MIN;
    }

    if(wanted_score > OOM_SCORE_ADJ_MAX) {
        netdata_log_error("Wanted Out-Of-Memory (OOM) score %d is too big. Using %d", (int)wanted_score, (int)OOM_SCORE_ADJ_MAX);
        wanted_score = OOM_SCORE_ADJ_MAX;
    }

    if(old_score == wanted_score) {
        netdata_log_info("Out-Of-Memory (OOM) score is already set to the wanted value %d", (int)old_score);
        return;
    }

    int written = 0;
    int fd = open("/proc/self/oom_score_adj", O_WRONLY | O_CLOEXEC);
    if(fd != -1) {
        snprintfz(buf, sizeof(buf) - 1, "%d", (int)wanted_score);
        ssize_t len = strlen(buf);
        if(len > 0 && write(fd, buf, (size_t)len) == len) written = 1;
        close(fd);

        if(written) {
            if(read_single_signed_number_file("/proc/self/oom_score_adj", &final_score))
                netdata_log_error("Adjusted my Out-Of-Memory (OOM) score to %d, but cannot verify it.", (int)wanted_score);
            else if(final_score == wanted_score)
                netdata_log_info("Adjusted my Out-Of-Memory (OOM) score from %d to %d.", (int)old_score, (int)final_score);
            else
                netdata_log_error("Adjusted my Out-Of-Memory (OOM) score from %d to %d, but it has been set to %d.", (int)old_score, (int)wanted_score, (int)final_score);
        }
        else
            netdata_log_error("Failed to adjust my Out-Of-Memory (OOM) score to %d. Running with %d. (systemd systems may change it via netdata.service)", (int)wanted_score, (int)old_score);
    }
    else
        netdata_log_error("Failed to adjust my Out-Of-Memory (OOM) score. Cannot open /proc/self/oom_score_adj for writing.");
}

static void process_nice_level(void) {
#ifdef HAVE_NICE
    int nice_level = (int)inicfg_get_number(&netdata_config, CONFIG_SECTION_GLOBAL, "process nice level", 0);
    if(nice(nice_level) == -1)
        netdata_log_error("Cannot set netdata CPU nice level to %d.", nice_level);
#endif // HAVE_NICE
}

#define SCHED_FLAG_NONE                      0x00
#define SCHED_FLAG_PRIORITY_CONFIGURABLE     0x01 // the priority is user configurable
#define SCHED_FLAG_KEEP_AS_IS                0x04 // do not attempt to set policy, priority or nice()
#define SCHED_FLAG_USE_NICE                  0x08 // use nice() after setting this policy

struct sched_def {
    char *name;
    int policy;
    int priority;
    uint8_t flags;
} scheduler_defaults[] = {

        // the order of array members is important!
        // the first defined is the default used by netdata

        // the available members are important too!
        // these are all the possible scheduling policies supported by netdata

    // do not change the scheduling priority
    { "keep", 0, 0, SCHED_FLAG_KEEP_AS_IS },
    { "none", 0, 0, SCHED_FLAG_KEEP_AS_IS },

#ifdef SCHED_BATCH
        { "batch", SCHED_BATCH, 0, SCHED_FLAG_USE_NICE },
#endif

#ifdef SCHED_OTHER
        { "other", SCHED_OTHER, 0, SCHED_FLAG_USE_NICE },
        { "nice",  SCHED_OTHER, 0, SCHED_FLAG_USE_NICE },
#endif

#ifdef SCHED_IDLE
        { "idle", SCHED_IDLE, 0, SCHED_FLAG_NONE },
#endif

#ifdef SCHED_RR
        { "rr", SCHED_RR, 0, SCHED_FLAG_PRIORITY_CONFIGURABLE },
#endif

#ifdef SCHED_FIFO
        { "fifo", SCHED_FIFO, 0, SCHED_FLAG_PRIORITY_CONFIGURABLE },
#endif

        // array termination
        { NULL, 0, 0, 0 }
};


#ifdef HAVE_SCHED_GETSCHEDULER
static void sched_getscheduler_report(void) {
    int sched = sched_getscheduler(0);
    if(sched == -1) {
        netdata_log_error("Cannot get my current process scheduling policy.");
        return;
    }
    else {
        int i;
        for(i = 0 ; scheduler_defaults[i].name ; i++) {
            if(scheduler_defaults[i].policy == sched) {
                if(scheduler_defaults[i].flags & SCHED_FLAG_PRIORITY_CONFIGURABLE) {
                    struct sched_param param;
                    if(sched_getparam(0, &param) == -1) {
                        netdata_log_error("Cannot get the process scheduling priority for my policy '%s'", scheduler_defaults[i].name);
                        return;
                    }
                    else {
                        netdata_log_info("Running with process scheduling policy '%s', priority %d", scheduler_defaults[i].name, param.sched_priority);
                    }
                }
                else if(scheduler_defaults[i].flags & SCHED_FLAG_USE_NICE) {
                    #ifdef HAVE_GETPRIORITY
                    int n = getpriority(PRIO_PROCESS, 0);
                    netdata_log_info("Running with process scheduling policy '%s', nice level %d", scheduler_defaults[i].name, n);
                    #else // !HAVE_GETPRIORITY
                    netdata_log_info("Running with process scheduling policy '%s'", scheduler_defaults[i].name);
                    #endif // !HAVE_GETPRIORITY
                }
                else {
                    netdata_log_info("Running with process scheduling policy '%s'", scheduler_defaults[i].name);
                }

                return;
            }
        }
    }
}
#endif /* HAVE_SCHED_GETSCHEDULER */

#ifdef HAVE_SCHED_SETSCHEDULER

static void sched_setscheduler_set(void) {

    if(scheduler_defaults[0].name) {
        const char *name = scheduler_defaults[0].name;
        int policy = scheduler_defaults[0].policy, priority = scheduler_defaults[0].priority;
        uint8_t flags = scheduler_defaults[0].flags;
        int found = 0;

        // read the configuration
        name = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "process scheduling policy", name);
        int i;
        for(i = 0 ; scheduler_defaults[i].name ; i++) {
            if(!strcmp(name, scheduler_defaults[i].name)) {
                found = 1;
                policy = scheduler_defaults[i].policy;
                priority = scheduler_defaults[i].priority;
                flags = scheduler_defaults[i].flags;

                if(flags & SCHED_FLAG_KEEP_AS_IS)
                    goto report;

                if(flags & SCHED_FLAG_PRIORITY_CONFIGURABLE)
                    priority = (int)inicfg_get_number(&netdata_config, CONFIG_SECTION_GLOBAL, "process scheduling priority", priority);

#ifdef HAVE_SCHED_GET_PRIORITY_MIN
                errno_clear();
                if(priority < sched_get_priority_min(policy)) {
                    netdata_log_error("scheduler %s (%d) priority %d is below the minimum %d. Using the minimum.", name, policy, priority, sched_get_priority_min(policy));
                    priority = sched_get_priority_min(policy);
                }
#endif
#ifdef HAVE_SCHED_GET_PRIORITY_MAX
                errno_clear();
                if(priority > sched_get_priority_max(policy)) {
                    netdata_log_error("scheduler %s (%d) priority %d is above the maximum %d. Using the maximum.", name, policy, priority, sched_get_priority_max(policy));
                    priority = sched_get_priority_max(policy);
                }
#endif
                break;
            }
        }

        if(!found) {
            netdata_log_error("Unknown scheduling policy '%s' - falling back to nice", name);
            goto fallback;
        }

        const struct sched_param param = {
                .sched_priority = priority
        };

        errno_clear();
        i = sched_setscheduler(0, policy, &param);
        if(i != 0) {
            netdata_log_error("Cannot adjust netdata scheduling policy to %s (%d), with priority %d. Falling back to nice.",
                              name,
                              policy,
                              priority);
        }
        else {
            netdata_log_info("Adjusted netdata scheduling policy to %s (%d), with priority %d.", name, policy, priority);
            if(!(flags & SCHED_FLAG_USE_NICE))
                goto report;
        }
    }

fallback:
    process_nice_level();

report:
    sched_getscheduler_report();
}
#else /* HAVE_SCHED_SETSCHEDULER */
static void sched_setscheduler_set(void) {
    process_nice_level();
}
#endif /* HAVE_SCHED_SETSCHEDULER */

// Create the pidfile and return its descriptor, or -1. A failure is logged and
// startup continues without a pidfile, as it always has.
// We are still root here, and the pidfile usually lives in a directory the
// "run as user" can write (init scripts create /var/run/netdata for it). So the
// entry is used only if it is a regular file with a single link: O_NOFOLLOW
// refuses a symbolic link, O_NONBLOCK keeps a FIFO from blocking the open, and
// the fstat() check refuses everything else - before it is truncated, written,
// or later chowned by become_user().
static int pidfile_create(void) {
    if(!pidfile || !*pidfile)
        return -1;

    int fd = open(pidfile, O_WRONLY | O_CREAT | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC, 0644);
    if(fd == -1) {
        netdata_log_error("Failed to open pidfile '%s'.", pidfile);
        return -1;
    }

    struct stat st;
    if(fstat(fd, &st) == -1 || !S_ISREG(st.st_mode) || st.st_nlink != 1) {
        netdata_log_error("Not using pidfile '%s': it is not a regular file with a single link.", pidfile);
        close(fd);
        return -1;
    }

    if(ftruncate(fd, 0) != 0) {
        netdata_log_error("Cannot truncate pidfile '%s'.", pidfile);
        close(fd);
        return -1;
    }

    char b[32];
    int len = snprintfz(b, sizeof(b), "%d\n", getpid());
    if(len <= 0 || write(fd, b, (size_t)len) != len) {
        netdata_log_error("Cannot write pidfile '%s'.", pidfile);
        close(fd);
        return -1;
    }

    return fd;
}

int become_daemon(int dont_fork, const char *user) {
    if(!dont_fork) {
        daemon_status_file_startup_step("startup(become daemon - fork1)");
        int i = fork();
        if(i == -1) {
            fatal("cannot fork");
            exit(1);
        }
        if(i != 0) {
            // the parent
            exit(0);
        }

        // the child
        gettid_uncached();
        nd_initialize_signals(false);
#ifdef HAVE_STACKTRACE
        stacktrace_flush();
#endif

        // become session leader
        if (setsid() < 0) {
            fatal("Cannot become session leader.");
            exit(2);
        }

        // fork() again
        daemon_status_file_startup_step("startup(become daemon - fork2)");
        i = fork();
        if(i == -1) {
            fatal("cannot fork for a second time");
            exit(1);
        }
        if(i != 0) {
            // the parent
            exit(0);
        }

        // the child
        gettid_uncached();
        nd_initialize_signals(false);
#ifdef HAVE_STACKTRACE
        stacktrace_flush();
#endif
    }

    // generate our pid file
    daemon_status_file_startup_step("startup(become daemon - write pid)");

    int pidfd = pidfile_create();

    // Set new file permissions
    umask(0007);

    // adjust my Out-Of-Memory score
    daemon_status_file_startup_step("startup(become daemon - oom)");
    oom_score_adj();

    // never become a problem
    daemon_status_file_startup_step("startup(become daemon - sched)");
    sched_setscheduler_set();

    if(user && *user) {
        daemon_status_file_startup_step("startup(become daemon - user)");
        if(become_user(user, pidfd) != 0) {
            netdata_log_error("Cannot switch to user '%s'. Continuing with current privileges.", user);
        }
        else
            netdata_log_info("Successfully switched to user '%s'.", user);
    }
    else {
        daemon_status_file_startup_step("startup(become daemon - dirs)");
        prepare_required_directories(getuid(), getgid());
    }

    daemon_status_file_startup_step("startup(become daemon - done)");
    if(pidfd != -1)
        close(pidfd);

    return(0);
}
