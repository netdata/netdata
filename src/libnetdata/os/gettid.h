// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GETTID_H
#define NETDATA_GETTID_H

#include <unistd.h>

pid_t os_gettid(void);
pid_t gettid_cached(void);
pid_t gettid_uncached(void);

// tests only: override the calling thread's cached id
void gettid_cached_set_for_tests(pid_t tid);

#endif //NETDATA_GETTID_H
