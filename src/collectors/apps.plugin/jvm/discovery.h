// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

struct pid_stat;

#ifdef NETDATA_APPS_JVM
extern bool apps_jvm_enabled;
bool apps_jvm_should_start(const char *setting);
void apps_jvm_stop(void);
void apps_jvm_scan_begin(void);
void apps_jvm_scan_missed(void);
void apps_jvm_scan_pid(struct pid_stat *p);
void apps_jvm_scan_roles(void);
void apps_jvm_submit(void);
#endif
