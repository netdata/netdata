// SPDX-License-Identifier: GPL-3.0-or-later

#include <semaphore.h>
#include <stdio.h>
#include <string.h>

int main(int argc, char **argv)
{
    if (argc != 2 || strncmp(argv[1], "/nd_test_pidshm_", sizeof("/nd_test_pidshm_") - 1))
        return 2;

    sem_t *sem = sem_open(argv[1], 0);
    if (sem == SEM_FAILED || sem_wait(sem) != 0) {
        perror("acquire fixture semaphore");
        return 1;
    }

    // Exit without posting. POSIX does not release a held semaphore on process exit.
    return 0;
}
