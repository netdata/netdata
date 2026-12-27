// SPDX-License-Identifier: GPL-3.0-or-later

#include "operations.h"

static bool stopped(const PROMQL_OPERATION *operation) {
    return __atomic_load_n(&operation->stop, __ATOMIC_RELAXED);
}

static int operation_result(const char *name, int errors) {
    errors += promql_operations_active();
    printf("{\"operation_case\":\"%s\",\"errors\":%d}\n", name, errors);
    return errors;
}

static int closed_socket_case(int sockets[2]) {
    PROMQL_OPERATION watched, unwatched;
    int errors = !promql_operation_begin(&watched, sockets[0]) || !promql_operation_begin(&unwatched, -1);
    promql_operations_tick();
    errors += stopped(&watched);
    shutdown(sockets[1], SHUT_RDWR);
    promql_operations_tick();
    errors += !stopped(&watched) || stopped(&unwatched);
    promql_operation_end(&watched);
    promql_operation_end(&unwatched);
    return operation_result("socket-close", errors);
}

static int cancel_id_case(void) {
    PROMQL_OPERATION first, second;
    int errors = !promql_operation_begin(&first, -1) || !promql_operation_begin(&second, -1);
    promql_operations_cancel_id(0);
    errors += stopped(&first) || stopped(&second);
    promql_operations_cancel_id(first.id);
    errors += !stopped(&first) || stopped(&second);
    promql_operation_end(&first);
    promql_operation_end(&second);
    return operation_result("cancel-id", errors);
}

static int retired_id_case(int fd) {
    PROMQL_OPERATION first, second;
    int errors = !promql_operation_begin(&first, fd);
    uint64_t retired = first.id;
    promql_operation_end(&first);
    errors += !promql_operation_begin(&second, fd) || !retired || second.id <= retired;
    promql_operations_cancel_id(retired);
    promql_operations_tick();
    errors += stopped(&second);
    promql_operation_end(&second);
    return operation_result("retired-id-same-fd", errors);
}

typedef struct {
    bool stop;
    uint64_t ticks;
} WATCHER;

static void *watcher_main(void *data) {
    WATCHER *watcher = data;
    do {
        promql_operations_tick();
        __atomic_add_fetch(&watcher->ticks, 1, __ATOMIC_RELEASE);
    } while(!__atomic_load_n(&watcher->stop, __ATOMIC_ACQUIRE));
    return NULL;
}

static int concurrent_retire_case(int fd) {
    WATCHER watcher = {0};
    pthread_t thread;
    if(pthread_create(&thread, NULL, watcher_main, &watcher)) return operation_result("watcher-retirement", 1);
    int errors = 0;
    uint64_t retired = 0;
    for(size_t i = 0; i < 256; i++) {
        PROMQL_OPERATION operation;
        errors += !promql_operation_begin(&operation, fd);
        promql_operations_cancel_id(retired);
        errors += stopped(&operation);
        retired = operation.id;
        promql_operation_end(&operation);
    }
    __atomic_store_n(&watcher.stop, true, __ATOMIC_RELEASE);
    errors += pthread_join(thread, NULL) != 0 || !watcher.ticks;
    return operation_result("watcher-retirement", errors);
}

static int shutdown_case(void) {
    PROMQL_OPERATION first, second, refused;
    int errors = !promql_operation_begin(&first, -1) || !promql_operation_begin(&second, -1);
    promql_operations_shutdown();
    errors += !stopped(&first) || !stopped(&second) || promql_operation_begin(&refused, -1);
    promql_operation_end(&first);
    promql_operation_end(&second);
    return operation_result("shutdown-admission", errors);
}

// The shutdown is final for the process.
int promql_operations_fixture(void) {
    int sockets[2];
    if(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets)) return 1;
    int errors = cancel_id_case() + retired_id_case(sockets[0]) + concurrent_retire_case(sockets[0]) +
        closed_socket_case(sockets) + shutdown_case();
    close(sockets[0]);
    close(sockets[1]);
    return errors;
}
