// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_UNIT_TEST_H
#define NETDATA_UNIT_TEST_H 1

#include "stdbool.h"

int unit_test_storage(void);
int unit_test(long delay, long shift);
int run_all_mockup_tests(void);
int unit_test_str2ld(void);
int unit_test_buffer(void);
int unit_test_static_threads(void);
int test_sqlite(void);
int unit_test_bitmaps(void);
int stacktrace_unittest(void);
#ifdef ENABLE_DBENGINE
int test_dbengine(void);
int dbengine_platform_unittest(void);
void generate_dbengine_dataset(unsigned history_seconds);
void dbengine_stress_test(unsigned TEST_DURATION_SEC, unsigned DSET_CHARTS, unsigned QUERY_THREADS,
                                 unsigned RAMP_UP_SECONDS, unsigned PAGE_CACHE_MB, unsigned DISK_SPACE_MB);

#endif

int command_argument_sanitization_tests(void);

#ifdef OS_WINDOWS
int perflibnamestest_main(void);
int cached_sid_username_unittest(void);
int unit_test_windows_virt_normalize(void);
int unit_test_windows_virt_resolution(void);
int unit_test_windows_container(void);
int unit_test_windows_os_version(void);
#endif

#endif /* NETDATA_UNIT_TEST_H */
