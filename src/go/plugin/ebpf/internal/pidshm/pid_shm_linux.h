// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_SHM_LINUX_H
#define NETDATA_GO_EBPF_PID_SHM_LINUX_H

#include <stddef.h>

#include "pid_shm_v6.h"

#define PID_SHM_MAX_ROWS 32768u /* v6 consumers reject larger mappings. */

// glibc prefixes named semaphore files with "sem.". musl uses the name directly.
#ifdef __GLIBC__
#define PID_SHM_SEM_PATH_PREFIX "/dev/shm/sem."
#else
#define PID_SHM_SEM_PATH_PREFIX "/dev/shm/"
#endif

struct pid_shm;

// A null name selects the production name. Tests use an isolated pair.
int pid_shm_open(struct pid_shm **, const char *shm_name, const char *sem_name, const char **operation);
int pid_shm_publish(struct pid_shm *, const struct ebpf_pid_stat *, size_t count, uint32_t flags,
                   uint32_t update_every_s, const char **operation);
void pid_shm_close(struct pid_shm *);

#endif
