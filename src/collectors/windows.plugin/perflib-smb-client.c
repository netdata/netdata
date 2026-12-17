// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"
#include "perflib-rrd.h"

#define SMB_CLIENT_OBJECT_NAME "SMB Client Shares"
#define SMB_CLIENT_NAME_PART_MAX 512

// A successful query may omit the object for a cycle; remove shares only after this many consecutive misses,
// matching perflib-iis-extra.c, so a transient omission does not obsolete and recreate every chart.
#define SMB_CLIENT_OBJECT_MISSING_CYCLES 12

// Average latency: PERF_AVERAGE_TIMER counters, collected in microseconds (the divisor charts milliseconds). All or
// nothing: false (a sample that cannot form an interval, or an out-of-range value) skips the chart this collection.
static bool smb_client_latency_values(
    const struct perflib_chart *chart,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    for (size_t d = 0; d < chart->dim_count; d++) {
        double ms;
        if (!perflib_average_timer_ms(&counters[d], &ms))
            return false;

        // (double)INT64_MAX rounds up to 2^63, which does not fit: reject it too
        double usec = ms * (double)USEC_PER_MS;
        if (usec >= (double)INT64_MAX)
            return false;

        values[d] = (collected_number)usec;
    }
    return true;
}

// Chart ids are built by smb_client_charts_update(): smb_client_<server>_<share>_<hash>_<.id>.
static const struct perflib_chart smb_client_charts[] = {
    {
        .id = "traffic",
        .family = "client shares",
        .context = "smb.client_share_traffic",
        .title = "SMB client share traffic",
        .units = "bytes/s",
        .priority = PRIO_SMB_CLIENT_SHARE_TRAFFIC,
        .chart_type = RRDSET_TYPE_AREA,
        PERFLIB_DIMS(
            PERFLIB_DIM("Read Bytes/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Write Bytes/sec", "write", -1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "requests",
        .family = "client shares",
        .context = "smb.client_share_requests",
        .title = "SMB client share requests",
        .units = "requests/s",
        .priority = PRIO_SMB_CLIENT_SHARE_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Read Requests/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Write Requests/sec", "write", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Metadata Requests/sec", "metadata", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "smbdirect_traffic",
        .family = "client shares",
        .context = "smb.client_share_smbdirect_traffic",
        .title = "SMB client share traffic via SMB Direct",
        .units = "bytes/s",
        .priority = PRIO_SMB_CLIENT_SHARE_SMBDIRECT_TRAFFIC,
        .chart_type = RRDSET_TYPE_AREA,
        PERFLIB_DIMS(
            PERFLIB_DIM("Read Bytes transmitted via SMB Direct/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Write Bytes transmitted via SMB Direct/sec", "write", -1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "smbdirect_requests",
        .family = "client shares",
        .context = "smb.client_share_smbdirect_requests",
        .title = "SMB client share requests via SMB Direct",
        .units = "requests/s",
        .priority = PRIO_SMB_CLIENT_SHARE_SMBDIRECT_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Read Requests transmitted via SMB Direct/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Write Requests transmitted via SMB Direct/sec", "write", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "turbo_io",
        .family = "client shares",
        .context = "smb.client_share_turbo_io",
        .title = "SMB client share Turbo I/O requests",
        .units = "requests/s",
        .priority = PRIO_SMB_CLIENT_SHARE_TURBO_IO,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Turbo I/O Reads/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Turbo I/O Writes/sec", "write", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "credit_stalls",
        .family = "client shares",
        .context = "smb.client_share_credit_stalls",
        .title = "SMB client share requests delayed by insufficient credits",
        .units = "stalls/s",
        .priority = PRIO_SMB_CLIENT_SHARE_CREDIT_STALLS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Credit Stalls/sec", "stalls", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "outstanding_requests",
        .family = "client shares",
        .context = "smb.client_share_outstanding_requests",
        .title = "SMB client share outstanding requests",
        .units = "requests",
        .priority = PRIO_SMB_CLIENT_SHARE_OUTSTANDING_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Current Data Queue Length", "outstanding", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        // PERF_COUNTER_100NS_QUEUELEN_TYPE: accumulated queue time in 100 ns ticks; its rate is the average queue length.
        .id = "avg_queue_length",
        .family = "client shares",
        .context = "smb.client_share_avg_queue_length",
        .title = "SMB client share average queue length",
        .units = "requests",
        .priority = PRIO_SMB_CLIENT_SHARE_AVG_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "Avg. Read Queue Length", "read", 1, (collected_number)(NS100_PER_MS * MSEC_PER_SEC),
                RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(
                "Avg. Write Queue Length", "write", 1, (collected_number)(NS100_PER_MS * MSEC_PER_SEC),
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "latency",
        .family = "client shares",
        .context = "smb.client_share_latency",
        .title = "SMB client share average request latency",
        .units = "milliseconds",
        .priority = PRIO_SMB_CLIENT_SHARE_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = smb_client_latency_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("Avg. sec/Read", "read", 1, (collected_number)USEC_PER_MS, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Avg. sec/Write", "write", 1, (collected_number)USEC_PER_MS, RRD_ALGORITHM_ABSOLUTE),
            // Count-weighted mean over reads and writes; not derivable from the read and write lines.
            PERFLIB_DIM("Avg. sec/Data Request", "data", 1, (collected_number)USEC_PER_MS, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_instance_chart_set smb_client_set = PERFLIB_INSTANCE_CHART_SET(
    smb_client_charts, .type = "smb", .module = "PerflibSMBClient", .label_key = "server");

struct smb_client_share {
    usec_t last_collected;
    struct perflib_instance_charts charts;
};

static DICTIONARY *smb_client_shares = NULL;

static void smb_client_share_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct smb_client_share *share = value;
    perflib_instance_charts_release(&share->charts);
}

static void initialize(void)
{
    smb_client_shares = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct smb_client_share));

    dictionary_register_delete_callback(smb_client_shares, smb_client_share_delete_cb, NULL);
}

// Splits an instance name such as "\server\share" into exactly two non-empty parts, as Windows Exporter does.
static bool smb_client_parse_instance(const char *name, char *server, char *share)
{
    const char *parts[2];
    size_t lengths[2];
    size_t count = 0;

    for (const char *s = name; *s;) {
        while (*s == '\\')
            s++;

        if (!*s)
            break;

        const char *start = s;
        while (*s && *s != '\\')
            s++;

        if (count == 2)
            return false;

        parts[count] = start;
        lengths[count] = (size_t)(s - start);
        count++;
    }

    if (count != 2 || lengths[0] >= SMB_CLIENT_NAME_PART_MAX || lengths[1] >= SMB_CLIENT_NAME_PART_MAX)
        return false;

    memcpy(server, parts[0], lengths[0]);
    server[lengths[0]] = '\0';
    memcpy(share, parts[1], lengths[1]);
    share[lengths[1]] = '\0';
    return true;
}

static void smb_client_charts_update(
    struct smb_client_share *share,
    const char *instance,
    const char *server,
    const char *share_name,
    const struct perflib_instance *inst,
    int update_every)
{
    bool hashed = false;
    uint32_t instance_hash = 0;

    for (size_t c = 0; c < _countof(smb_client_charts); c++) {
        // the id is used only to create the chart: build it only while the chart does not exist
        char id[RRD_ID_LENGTH_MAX + 1] = "";
        if (!share->charts.st || !share->charts.st[c]) {
            // Sanitizing merges the server/share boundary and maps symbols such as '$' to '_', so distinct shares
            // (e.g. "C$" and "C_") could share chart IDs. A hash of the raw instance name keeps them apart across
            // restarts.
            if (!hashed) {
                instance_hash = (uint32_t)XXH3_64bits(instance, strlen(instance));
                hashed = true;
            }

            snprintfz(
                id,
                sizeof(id),
                "smb_client_%s_%s_%08x_%s",
                server,
                share_name,
                (unsigned)instance_hash,
                smb_client_charts[c].id);
            netdata_fix_chart_name(id);
        }

        bool created;
        RRDSET *st = perflib_instance_chart_update(
            &smb_client_set, &share->charts, c, id, server, inst, update_every, &created);
        if (!st) {
            // Nothing written this collection: complete the existing chart with its dimensions unset, so any due
            // storage slots are recorded as gaps instead of being interpolated from the next sample.
            if (share->charts.st && share->charts.st[c])
                rrdset_done(share->charts.st[c]);
            continue;
        }

        if (created)
            rrdlabels_add(st->rrdlabels, "share", share_name, RRDLABEL_SRC_AUTO);

        rrdset_done(st);
    }
}

static void smb_client_shares_remove(bool all, usec_t now_ut)
{
    perflib_dictionary_remove_stale(
        smb_client_shares, offsetof(struct smb_client_share, last_collected), now_ut, all);
}

static void do_smb_client_shares(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    static size_t missing_object_cycles = 0;

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, SMB_CLIENT_OBJECT_NAME);
    if (!pObjectType) {
        // Charts gap while the object is missing; a persistent absence means no client shares remain.
        if (++missing_object_cycles >= SMB_CLIENT_OBJECT_MISSING_CYCLES) {
            smb_client_shares_remove(true, 0);
            missing_object_cycles = 0;
        }
        return;
    }
    missing_object_cycles = 0;

    usec_t now_ut = now_monotonic_usec();
    bool complete = true;

    char server[SMB_CLIENT_NAME_PART_MAX];
    char share_name[SMB_CLIENT_NAME_PART_MAX];

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            complete = false;
            break;
        }

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            // Keep this cycle's valid shares, but do not evict from an incomplete snapshot.
            complete = false;
            continue;
        }

        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        if (!smb_client_parse_instance(windows_shared_buffer, server, share_name)) {
            nd_log_limit_static_global_var(erl, 3600, 0);
            nd_log_limit(
                &erl,
                NDLS_COLLECTORS,
                NDLP_WARNING,
                "WINDOWS: PERFLIB: skipping '%s' instance with unexpected name '%s'",
                SMB_CLIENT_OBJECT_NAME,
                windows_shared_buffer);
            continue;
        }

        struct smb_client_share *share =
            dictionary_set(smb_client_shares, windows_shared_buffer, NULL, sizeof(*share));
        if (!share) {
            complete = false;
            continue;
        }

        share->last_collected = now_ut;

        struct perflib_instance inst = {
            .pDataBlock = pDataBlock,
            .pObjectType = pObjectType,
            .pi = pi,
            .data = share,
        };
        smb_client_charts_update(share, windows_shared_buffer, server, share_name, &inst, update_every);
    }

    if (complete)
        smb_client_shares_remove(false, now_ut);
}

void do_PerflibSMBClient_cleanup(void)
{
    dictionary_destroy(smb_client_shares);
    smb_client_shares = NULL;
}

int do_PerflibSMBClient(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    DWORD id = RegistryFindIDByName(SMB_CLIENT_OBJECT_NAME);
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        // A failed query is transient: keep the charts and retry next cycle.
        return 0;

    do_smb_client_shares(pDataBlock, update_every);

    return 0;
}
