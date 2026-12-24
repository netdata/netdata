// SPDX-License-Identifier: GPL-3.0-or-later

// The hosts, for the crate `netdata-agent`. The contract of each function is in src/crates/netdata-agent/src/sys/hosts.rs.

#include "rrd.h"
#include "netdata-agent.h"

RRDHOST_ACQUIRED *nd_agent_host_entry_next(RRDHOST_ACQUIRED *after) {
    return (RRDHOST_ACQUIRED *)dictionary_acquired_item_next(rrdhost_root_index, (const DICTIONARY_ITEM *)after);
}

const char *nd_agent_host_entry_guid(const RRDHOST_ACQUIRED *entry) {
    return dictionary_acquired_item_name((const DICTIONARY_ITEM *)entry);
}

static nd_agent_host_pin_t rrdhost_pin_loaded(RRDHOST *host) {
    if(!rrdhost_pin_try(host))
        return ND_AGENT_HOST_PIN_BUSY;

    nd_agent_host_pin_t result = ND_AGENT_HOST_PIN_BUSY;
    switch(__atomic_load_n(&host->rrdctx.initial_load, __ATOMIC_ACQUIRE)) {
        case RRD_CONTEXT_LOAD_COMPLETE:
            return ND_AGENT_HOST_PIN_PINNED;

        case RRD_CONTEXT_LOAD_UNAVAILABLE:
            result = ND_AGENT_HOST_PIN_LOAD_FAILED;
            break;

        case RRD_CONTEXT_LOAD_UNLOADED:
        case RRD_CONTEXT_LOAD_LOADING:
            break;
    }

    rrdhost_pin_release(host);
    return result;
}

nd_agent_host_pin_t nd_agent_host_pin(RRDHOST_ACQUIRED *entry, RRDHOST **host) {
    nd_agent_host_pin_t result = ND_AGENT_HOST_PIN_GONE;

    // A removal takes the host out of the index under the write lock before it frees it. So while this lock is held, the
    // host of an entry that is still in the index is valid. The address of the host says nothing: it can be used again.
    rrd_rdlock();

    RRDHOST_ACQUIRED *current = rrdhost_find_and_acquire(nd_agent_host_entry_guid(entry));
    if(current == entry) {
        RRDHOST *found = rrdhost_acquired_to_rrdhost(entry);
        result = rrdhost_pin_loaded(found);
        if(result == ND_AGENT_HOST_PIN_PINNED)
            *host = found;
    }
    rrdhost_acquired_release(current);

    rrd_rdunlock();
    return result;
}

void nd_agent_host_unpin(RRDHOST *host) {
    rrdhost_pin_release(host);
}

const char *nd_agent_host_guid(const RRDHOST *host) {
    return host->machine_guid;
}

STRING *nd_agent_host_name(RRDHOST *host) {
    RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
    STRING *name = string_dup(identity.hostname);
    rrdhost_identity_release(&identity);
    return name;
}

size_t nd_agent_host_labels(RRDHOST *host, STRING **pairs, size_t capacity) {
    return rrdlabels_pairs_dup(host->rrdlabels, pairs, capacity);
}
