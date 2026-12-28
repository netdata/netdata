// SPDX-License-Identifier: GPL-3.0-or-later
// Runs only as PID 1 in a disposable container with its own PID and mount namespaces.
#define _GNU_SOURCE
#include "../../jvm/perfdata.h"
#include <fcntl.h>
#include <inttypes.h>
#include <signal.h>
#include <time.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "fixture check failed at %d\n", __LINE__); exit(1); } } while (0)

static void watchdog(int signo) {
    _exit(128 + signo);
}

static void pause_ms(long ms) {
    struct timespec delay = {.tv_nsec = ms * 1000000L};
    CHECK(nanosleep(&delay, NULL) == 0);
}

static JVM_PERFDATA read_sample(int fd) {
    uint8_t bytes[JVM_PERFDATA_MAX_BYTES];
    JVM_PERFDATA_HEADER check;
    struct stat st;
    CHECK(fstat(fd, &st) == 0 && st.st_size > 0 && st.st_size <= JVM_PERFDATA_MAX_BYTES);
    CHECK(pread(fd, bytes, st.st_size, 0) == st.st_size);
    CHECK(pread(fd, &check, sizeof(check), 0) == sizeof(check));
    JVM_PERFDATA result;
    JVM_PERFDATA_STATUS status = jvm_perfdata_decode(bytes, st.st_size, &check, &result);
    if (status != JVM_PERFDATA_OK)
        fprintf(stderr, "decoder status %d\n", (int)status);
    CHECK(status == JVM_PERFDATA_OK);
    return result;
}

static void reference(FILE *to, FILE *from) {
    char line[256];
    CHECK(fputs("sample\n", to) >= 0 && !fflush(to) && fgets(line, sizeof(line), from));
    CHECK(strspn(line, "0123456789 -\n") == strlen(line));
    fputs(line, stdout);
}

static void print_sample(JVM_PERFDATA sample) {
    JVM_SIGNAL fields[] = {sample.live_threads, sample.loaded_classes, sample.heap_used_bytes,
                           sample.young_collections, sample.full_collections, sample.g1_concurrent_phases, sample.ticks};
    printf("%u %u", sample.java_major, (unsigned)sample.policy);
    for (size_t i = 0; i < sizeof(fields) / sizeof(fields[0]); i++)
        printf(" %u %" PRIu64, (unsigned)fields[i].state, fields[i].value);
    putchar('\n');
}

static int exercise(char **args, int previous) {
    int commands[2], responses[2];
    CHECK(!pipe(commands) && !pipe(responses));
    pid_t pid = fork();
    CHECK(pid >= 0);
    if (!pid) {
        CHECK(dup2(commands[0], STDIN_FILENO) >= 0 && dup2(responses[1], STDOUT_FILENO) >= 0);
        close(commands[0]);
        close(commands[1]);
        close(responses[0]);
        close(responses[1]);
        args[0] = "java";
        args[1] = previous >= 0 ? "-Ddiscard=true" : "-Ddiscard=false";
        execvp(args[0], args);
        _exit(2);
    }
    close(commands[0]);
    close(responses[1]);
    FILE *to = fdopen(commands[1], "w"), *from = fdopen(responses[0], "r");
    char line[256], path[128];
    CHECK(to && from && fgets(line, sizeof(line), from));
    snprintf(path, sizeof(path), "/tmp/hsperfdata_nobody/%d", (int)pid);
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    CHECK(fd >= 0);
    if (previous >= 0) {
        // A replaced owner gets a fresh file even if the old descriptor is still readable.
        struct stat old, current;
        CHECK(!fstat(previous, &old) && !fstat(fd, &current));
        CHECK(!old.st_nlink && current.st_nlink == 1);
        CHECK(old.st_dev != current.st_dev || old.st_ino != current.st_ino);
        close(previous);
    }

    const char *phases[] = {"base", "load", "release"};
    for (unsigned phase = 0; phase < 3; phase++) {
        CHECK(fprintf(to, "%s\n", phases[phase]) > 0 && !fflush(to));
        CHECK(fgets(line, sizeof(line), from) && strcmp(line, "ready\n") == 0);
        for (unsigned i = 0; i < 3; i++) {
            reference(to, from);
            print_sample(read_sample(fd));
            reference(to, from);
            pause_ms(180);
        }
    }

    // Only the unreaped child that just answered the reference commands can own this PID.
    int status;
    CHECK(waitpid(pid, &status, WNOHANG) == 0 && kill(pid, SIGSTOP) == 0);
    CHECK(waitpid(pid, &status, WUNTRACED) == pid && WIFSTOPPED(status));
    JVM_PERFDATA stopped = read_sample(fd);
    pause_ms(350);
    JVM_PERFDATA frozen = read_sample(fd);
    CHECK(kill(pid, SIGCONT) == 0);
    pause_ms(400);
    JVM_PERFDATA resumed = read_sample(fd);
    CHECK(stopped.ticks.value == frozen.ticks.value);
    CHECK(stopped.live_threads.value == frozen.live_threads.value);
    if (stopped.java_major != 25)
        CHECK(stopped.ticks.state == JVM_SIGNAL_PRESENT && resumed.ticks.value > frozen.ticks.value);
    else
        CHECK(stopped.ticks.state == JVM_SIGNAL_MISSING && resumed.ticks.state == JVM_SIGNAL_MISSING);

    fclose(to);
    fclose(from);
    CHECK(waitpid(pid, &status, 0) == pid && WIFEXITED(status) && WEXITSTATUS(status) == 0);
    struct stat st;
    CHECK(!fstat(fd, &st) && st.st_nlink == 0);
    return fd;
}

int main(int argc, char **argv) {
    CHECK(getpid() == 1 && getuid() == 65534 && access("/.dockerenv", F_OK) == 0 && argc > 2);
    // Linux namespace init ignores the default terminating action of SIGALRM.
    struct sigaction action = {.sa_handler = watchdog};
    CHECK(!sigemptyset(&action.sa_mask) && !sigaction(SIGALRM, &action, NULL));
    alarm(55);
    int previous = exercise(argv, -1);
    int final = exercise(argv, previous);
    close(final);
    return 0;
}
