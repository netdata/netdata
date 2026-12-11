// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_CGROUP_EBPFGO_PID_CHARGE_H
#define NETDATA_CGROUP_EBPFGO_PID_CHARGE_H

#include "cgroup_ebpfgo_shared_memory.h"

// Each module embeds this as the first member of its per-PID interval record.
typedef struct {
    bool matched;
} cgroup_pid_charge_t;

DEFINE_JUDYL_TYPED(PID_CHARGES, cgroup_pid_charge_t *);

static inline void *cgroup_pid_charge_get(PID_CHARGES_JudyLSet *charges, uint32_t pid, size_t size)
{
    cgroup_pid_charge_t *charge = PID_CHARGES_GET(charges, pid);
    if (!charge) {
        charge = callocz(1, size);
        if (unlikely(!PID_CHARGES_SET(charges, pid, charge))) {
            freez(charge);
            return NULL;
        }
    }

    charge->matched = true;
    return charge;
}

static inline void cgroup_pid_charges_prune(PID_CHARGES_JudyLSet *charges,
                                           bool (*still_published)(const void *, const struct ebpf_pid_stat *))
{
    Word_t pid = 0;
    for (cgroup_pid_charge_t *charge = PID_CHARGES_FIRST(charges, &pid);
         charge; charge = PID_CHARGES_NEXT(charges, &pid)) {
        if (charge->matched) {
            charge->matched = false;
            continue;
        }

        // A consumed interval can return while its PID is outside monitored groups.
        const struct ebpf_pid_stat *item = cgroup_ebpfgo_shared_memory_lookup((pid_t)pid);
        if ((!item || !still_published(charge, item)) && PID_CHARGES_DEL(charges, pid))
            freez(charge);
    }
}

static inline void cgroup_pid_charge_free(Word_t pid __maybe_unused, cgroup_pid_charge_t *charge, void *data __maybe_unused)
{
    freez(charge);
}

static inline void cgroup_pid_charges_clear(PID_CHARGES_JudyLSet *charges)
{
    PID_CHARGES_FREE(charges, cgroup_pid_charge_free, NULL);
}

#endif
