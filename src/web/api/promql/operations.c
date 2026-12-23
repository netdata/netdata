// SPDX-License-Identifier: GPL-3.0-or-later

#include "operations.h"

static pthread_mutex_t operations_lock = PTHREAD_MUTEX_INITIALIZER;
static PROMQL_OPERATION *operations;
static uint64_t last_id;
static bool stopping;

static void operation_stop(PROMQL_OPERATION *operation) {
    __atomic_store_n(&operation->stop, true, __ATOMIC_RELAXED);
}

bool promql_operation_begin(PROMQL_OPERATION *operation, int fd) {
    pthread_mutex_lock(&operations_lock);
    bool begun = !stopping;
    if(begun) {
        *operation = (PROMQL_OPERATION){.next = operations, .id = ++last_id, .fd = fd};
        operations = operation;
    }
    pthread_mutex_unlock(&operations_lock);
    return begun;
}

void promql_operation_end(PROMQL_OPERATION *operation) {
    pthread_mutex_lock(&operations_lock);
    PROMQL_OPERATION **link = &operations;
    while(*link != operation) link = &(*link)->next;
    *link = operation->next;
    pthread_mutex_unlock(&operations_lock);
}

void promql_operations_cancel_id(uint64_t id) {
    if(!id) return;
    pthread_mutex_lock(&operations_lock);
    for(PROMQL_OPERATION *operation = operations; operation; operation = operation->next)
        if(operation->id == id) { operation_stop(operation); break; }
    pthread_mutex_unlock(&operations_lock);
}

void promql_operations_tick(void) {
    pthread_mutex_lock(&operations_lock);
    for(PROMQL_OPERATION *operation = operations; operation; operation = operation->next)
        if(operation->fd >= 0 && is_socket_closed(operation->fd)) operation_stop(operation);
    pthread_mutex_unlock(&operations_lock);
}

void promql_operations_shutdown(void) {
    pthread_mutex_lock(&operations_lock);
    stopping = true;
    for(PROMQL_OPERATION *operation = operations; operation; operation = operation->next) operation_stop(operation);
    pthread_mutex_unlock(&operations_lock);
}

bool promql_operations_active(void) {
    pthread_mutex_lock(&operations_lock);
    bool active = operations != NULL;
    pthread_mutex_unlock(&operations_lock);
    return active;
}
