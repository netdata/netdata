// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_RW_SPINLOCK_H
#define NETDATA_RW_SPINLOCK_H

#include "libnetdata/common.h"
#include "spinlock.h"

typedef struct netdata_rw_spinlock {
    uint32_t writer;    // tid of the write holder, 0 = none (not pid_t: 64-bit on mingw-w64 x64)
    uint32_t counter;
} RW_SPINLOCK;

#define RW_SPINLOCK_INITIALIZER { .counter = 0, .writer = 0, }

void rw_spinlock_init_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
void rw_spinlock_read_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
void rw_spinlock_read_unlock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
void rw_spinlock_write_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
void rw_spinlock_write_unlock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
bool rw_spinlock_tryread_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);
bool rw_spinlock_trywrite_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func);


#define rw_spinlock_init(rw_spinlock) rw_spinlock_init_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_read_lock(rw_spinlock) rw_spinlock_read_lock_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_read_unlock(rw_spinlock) rw_spinlock_read_unlock_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_write_lock(rw_spinlock) rw_spinlock_write_lock_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_write_unlock(rw_spinlock) rw_spinlock_write_unlock_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_tryread_lock(rw_spinlock) rw_spinlock_tryread_lock_with_trace(rw_spinlock, __FUNCTION__)
#define rw_spinlock_trywrite_lock(rw_spinlock) rw_spinlock_trywrite_lock_with_trace(rw_spinlock, __FUNCTION__)

// The "[holder: ...]" suffix of the 3600s deadlock fatal; separate so the unit test can check it.
void rw_spinlock_deadlock_holder_format(char *dst, size_t dst_size,
                                        uint32_t self, uint32_t writer, uint32_t first_writer,
                                        uint32_t readers, uint32_t readers_min, uint32_t readers_max);

// The persisted fatal message holds 511 characters (status-file fatal.message); the deadlock fatal stays within it.
#define RW_SPINLOCK_DEADLOCK_MESSAGE_MAX 512

// What follows the holder suffix: the writer's thread, or the threads recorded as holding the lock for reading.
// Separate (with its two helpers) so the unit test can check it.
void rw_spinlock_deadlock_holder_details(char *dst, size_t dst_size, RW_SPINLOCK *rw_spinlock,
                                         uint32_t self, uint32_t writer);
size_t rw_spinlock_readers_sample(RW_SPINLOCK *rw_spinlock, uint32_t *tids, size_t max, bool *self_holds);
void rw_spinlock_describe_thread(char *dst, size_t dst_size, uint32_t tid);

int rw_spinlock_unittest(void);

#endif //NETDATA_RW_SPINLOCK_H
