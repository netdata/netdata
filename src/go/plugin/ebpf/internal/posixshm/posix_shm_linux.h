// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_POSIX_SHM_LINUX_H
#define NETDATA_GO_EBPF_POSIX_SHM_LINUX_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

// glibc prefixes named semaphore files with "sem.". musl uses the name directly.
#ifdef __GLIBC__
#define POSIX_SHM_SEM_PATH_PREFIX "/dev/shm/sem."
#else
#define POSIX_SHM_SEM_PATH_PREFIX "/dev/shm/"
#endif

struct posix_shm;

int posix_shm_open(struct posix_shm **, const char *shm_name, const char *sem_name, size_t row_size,
                   uint32_t max_rows, bool allow_partial_existing_rows, const char **operation);
int posix_shm_publish(struct posix_shm *, const void *rows, size_t bytes, uint32_t flags,
                      uint32_t update_every_s, const char **operation);
void posix_shm_close(struct posix_shm *);

#endif
