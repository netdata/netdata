// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_DBENGINE_READ_TYPES_H
#define NETDATA_DBENGINE_READ_TYPES_H

#include "libnetdata/libnetdata.h"

typedef enum {
    RRDENG_READ_OK = 0,
    RRDENG_READ_CANCELLED,
    RRDENG_READ_IO,
    RRDENG_READ_EXTENT,
    RRDENG_READ_CHECKSUM,
    RRDENG_READ_DECOMPRESSION,
    RRDENG_READ_DESCRIPTOR,
    RRDENG_READ_PAYLOAD,
    RRDENG_READ_EXPIRED,
} RRDENG_READ_ERROR_CODE;

typedef struct {
    RRDENG_READ_ERROR_CODE code;
    int system_errno;
    uint32_t file, block, slot;
} RRDENG_READ_ERROR;

struct rrdeng_read_ahead;

typedef struct {
    void *context;
    bool (*poll)(void *context);
    // Called synchronously only for disk demand, before handing work to the extent worker.
    void (*read_ahead)(void *context, struct rrdeng_read_ahead *ahead);
} RRDENG_READ_OPERATION;

static inline bool rrdeng_read_operation_poll(const RRDENG_READ_OPERATION *operation) {
    return !operation || !operation->poll || operation->poll(operation->context);
}

typedef enum {
    RRDENG_PAGE_UNVERIFIED = 0,
    RRDENG_PAGE_COLLECTED,
    RRDENG_PAGE_LOADED,
    RRDENG_PAGE_FAILED,
} RRDENG_PAGE_ORIGIN;

typedef struct {
    uint32_t file, block, bytes, slot;
} RRDENG_PAGE_LOCATION;

typedef struct rrdeng_page_ticket RRDENG_PAGE_TICKET;

static inline bool rrdeng_page_location_equal(RRDENG_PAGE_LOCATION a, RRDENG_PAGE_LOCATION b) {
    return a.bytes && a.file == b.file && a.block == b.block && a.bytes == b.bytes && a.slot == b.slot;
}

typedef struct {
    uint32_t lock_initialized;
    SPINLOCK lock;
    RRDENG_PAGE_ORIGIN origin;
    RRDENG_READ_ERROR error;
    time_t first, last;
    uint32_t cadence, entries;
    uint32_t extent_bytes;
    RRDENG_PAGE_TICKET *ticket;
} RRDENG_PAGE_PROVENANCE;

static inline RRDENG_PAGE_LOCATION rrdeng_page_provenance_location(const RRDENG_PAGE_PROVENANCE *provenance) {
    return (RRDENG_PAGE_LOCATION){
        .file = provenance->error.file, .block = provenance->error.block,
        .bytes = provenance->extent_bytes, .slot = provenance->error.slot,
    };
}

static inline void rrdeng_page_provenance_lock(RRDENG_PAGE_PROVENANCE *provenance) {
    uint32_t expected = 0;
    if(__atomic_compare_exchange_n(&provenance->lock_initialized, &expected, 1, false,
                                  __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) {
        spinlock_init(&provenance->lock);
        __atomic_store_n(&provenance->lock_initialized, 2, __ATOMIC_RELEASE);
    }
    else while(__atomic_load_n(&provenance->lock_initialized, __ATOMIC_ACQUIRE) != 2)
        sleep_usec(1);
    spinlock_lock(&provenance->lock);
}

static inline void rrdeng_page_provenance_unlock(RRDENG_PAGE_PROVENANCE *provenance) {
    spinlock_unlock(&provenance->lock);
}

#endif
