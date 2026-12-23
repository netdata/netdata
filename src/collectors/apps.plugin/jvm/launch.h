// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define JVM_NAME_SIZE 64

// Complete /proc/PID/cmdline bytes, including the final NUL. Only the launch target is eligible.
// Do not display a candidate before confirming the required launcher version (zero means any).
bool jvm_launch_name(const char *argv, size_t bytes, char name[JVM_NAME_SIZE], uint8_t *min_java);
