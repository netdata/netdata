// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "inventory.h"

struct pid_stat;
void jvm_role(struct pid_stat *p, JVM_ROLE *role);
void jvm_process_key(JVM_OWNER owner, const char *boot, char key[JVM_HASH_SIZE]);
