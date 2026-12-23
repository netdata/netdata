// SPDX-License-Identifier: GPL-3.0-or-later
// Explicit Linux integration target only. Never log identities, paths or source contents.
#include "../../jvm/supervisor.h"
#include <inttypes.h>
#include <stdio.h>

void apps_jvm_test_observe(JVM_SUPERVISOR *supervisor) {
    JVM_DISCOVERY d;
    if (!jvm_supervisor_view(supervisor, &d) || !d.view.scan.revision)
        return;

    unsigned eligible = 0, pending = 0, heap = 0, init = 0;
    unsigned outcomes[JVM_BAD_RESULT + 1] = {0};
    uint64_t dispatch = 0, read = 0, availability = 0;
    for (size_t i = 0; i < d.view.count; i++) {
        JVM_ROW *r = &d.view.rows[i];
        outcomes[r->attempt]++;
        if (r->pending)
            pending++;
        if (!r->eligible)
            continue;
        eligible++;
        heap += r->sample.data.heap_used_bytes.state == JVM_SIGNAL_PRESENT;
        init += d.roles[i].init_parent && d.roles[i].same_cgroup;
        if (r->sample.job.scan != d.view.scan.revision)
            continue;
        uint64_t start = r->sample.job.started.boot_us;
        uint64_t observed = r->sample.observed.boot_us;
        if (start - d.view.scan.boot_us > dispatch)
            dispatch = start - d.view.scan.boot_us;
        if (observed - start > read)
            read = observed - start;
        if (r->received.boot_us - observed > availability)
            availability = r->received.boot_us - observed;
    }
    fprintf(stderr, "JVM scan=%"PRIu64" state=%u reader=%u count=%zu excluded=%zu omitted=%zu capacity=%zu "
            "eligible=%u pending=%u heap=%u init=%u absent=%u denied=%u unsafe=%u budget=%u "
            "timeout=%u exit=%u channel=%u bad=%u dispatch=%"PRIu64" read=%"PRIu64" availability=%"PRIu64"\n",
            d.view.scan.revision, d.view.scan.state, d.view.reader_state, d.view.count, d.excluded,
            d.view.scan.omitted, d.view.capacity_loss, eligible, pending, heap, init,
            outcomes[JVM_NO_FILE], outcomes[JVM_DENIED], outcomes[JVM_AMBIGUOUS], outcomes[JVM_BUDGET],
            outcomes[JVM_EXPIRED], outcomes[JVM_WORKER_EXIT], outcomes[JVM_CHANNEL_ERROR], outcomes[JVM_BAD_RESULT],
            dispatch, read, availability);
}
