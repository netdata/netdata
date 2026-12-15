// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

#define CONFIG_SECTION_PERFLIB_MSMQ "plugin:windows:PerflibMSMQ"
#define MSMQ_DEFAULT_INDIVIDUAL_QUEUES 100

// The table rows; the Other (aggregated) charts index their sums with them.
enum msmq_row {
    MSMQ_ROW_MESSAGES,
    MSMQ_ROW_BYTES,
    MSMQ_ROW_JOURNAL_MESSAGES,
    MSMQ_ROW_JOURNAL_BYTES,
};

// One chart per queue and counter, each with one dimension: <type>.msmq_queue_<queue>_<hash>_<row id>.
static const struct perflib_chart msmq_queue_charts[] = {
    [MSMQ_ROW_MESSAGES] = {
        .type = "msmq_queue_messages",
        .id = "messages",
        .family = "queues",
        .context = "msmq.queue_messages",
        .title = "MSMQ messages in queue",
        .units = "messages",
        .priority = PRIO_MSMQ_QUEUE_MESSAGES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Messages in Queue", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [MSMQ_ROW_BYTES] = {
        .type = "msmq_queue_bytes",
        .id = "bytes",
        .family = "queues",
        .context = "msmq.queue_bytes",
        .title = "MSMQ bytes in queue",
        .units = "bytes",
        .priority = PRIO_MSMQ_QUEUE_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Bytes in Queue", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [MSMQ_ROW_JOURNAL_MESSAGES] = {
        .type = "msmq_queue_journal_messages",
        .id = "journal_messages",
        .family = "journal",
        .context = "msmq.queue_journal_messages",
        .title = "MSMQ messages in journal queue",
        .units = "messages",
        .priority = PRIO_MSMQ_JOURNAL_MESSAGES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Messages in Journal Queue", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [MSMQ_ROW_JOURNAL_BYTES] = {
        .type = "msmq_queue_journal_bytes",
        .id = "journal_bytes",
        .family = "journal",
        .context = "msmq.queue_journal_bytes",
        .title = "MSMQ bytes in journal queue",
        .units = "bytes",
        .priority = PRIO_MSMQ_JOURNAL_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Bytes in Journal Queue", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

#define MSMQ_COUNTERS _countof(msmq_queue_charts)

struct msmq_queue {
    usec_t last_collected;
    // One per msmq_queue_charts row, in the same order; sampled before the top-N cut, which also needs them.
    COUNTER_DATA counters[MSMQ_COUNTERS];
    struct perflib_instance_charts charts;
};

typedef struct {
    DICT_ITEM_CONST DICTIONARY_ITEM *item;
    struct msmq_queue *mq;
} MSMQ_SAMPLE;

static int msmq_sample_compare(const void *a, const void *b)
{
    const MSMQ_SAMPLE *sa = a, *sb = b;
    const char *name_a = dictionary_acquired_item_name(sa->item);
    const char *name_b = dictionary_acquired_item_name(sb->item);
    int cmp = strcasecmp(name_a, name_b);
    return cmp ? cmp : strcmp(name_a, name_b);
}

// The charts use the counters sampled this collection instead of reading them again.
static bool msmq_queue_read(const struct perflib_instance *inst, COUNTER_DATA *cd)
{
    const struct msmq_queue *mq = inst->data;
    for (size_t c = 0; c < MSMQ_COUNTERS; c++) {
        if (mq->counters[c].key == cd->key) {
            cd->current = mq->counters[c].current;
            return mq->counters[c].updated;
        }
    }
    return false;
}

// The queue name is truncated to fit the ID limit; the hash of the full name keeps truncated IDs unique.
static void msmq_queue_chart_id(
    const struct perflib_instance_chart_set *set __maybe_unused,
    const struct perflib_chart *chart,
    const char *instance_id,
    char *id,
    size_t size)
{
    windows_plugin_instance_chart_id(
        id, size, strlen(chart->type), "msmq_queue_", instance_id, chart->id, strlen(chart->id));
}

static const struct perflib_instance_chart_set msmq_queue_set = PERFLIB_INSTANCE_CHART_SET(
    msmq_queue_charts,
    .module = "PerflibMSMQ",
    .label_key = "queue",
    .read = msmq_queue_read,
    .chart_id = msmq_queue_chart_id);

static DICTIONARY *msmq_queues = NULL;
static SIMPLE_PATTERN *queues_to_chart = NULL;
static SIMPLE_PATTERN *queues_to_ignore = NULL;
static long long max_individual_queues = MSMQ_DEFAULT_INDIVIDUAL_QUEUES;
static RRDSET *other_st_messages, *other_st_bytes, *other_st_journal_messages, *other_st_journal_bytes;
static RRDDIM *other_rd_messages, *other_rd_bytes, *other_rd_journal_messages, *other_rd_journal_bytes;

static void msmq_chart_obsolete(RRDSET **st, RRDDIM **rd)
{
    rrdset_is_obsolete___safe_from_collector_thread(*st);
    *st = NULL;
    *rd = NULL;
}

static void msmq_queue_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct msmq_queue *mq = value;
    perflib_instance_charts_release(&mq->charts);
}

static void msmq_queue_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct msmq_queue *mq = value;

    for (size_t c = 0; c < MSMQ_COUNTERS; c++)
        mq->counters[c].key = msmq_queue_charts[c].dims[0].cd.key;
}

static SIMPLE_PATTERN *msmq_pattern_create(const char *input)
{
    char *patterns = windows_plugin_normalize_patterns(input);
    SIMPLE_PATTERN *pattern = simple_pattern_create(patterns, ",|", SIMPLE_PATTERN_EXACT, false);
    freez(patterns);
    return pattern;
}

// _Total and ignored queues never enter msmq_queues: no charts, no share of Other, no dictionary
// growth for churning queue names.
static bool msmq_queue_skipped(const char *name)
{
    return strcasecmp(name, "_Total") == 0 || simple_pattern_matches(queues_to_ignore, name);
}

static void initialize(void)
{
    queues_to_chart = msmq_pattern_create(
        inicfg_get(&netdata_config, CONFIG_SECTION_PERFLIB_MSMQ, "queues to chart individually", "*"));
    queues_to_ignore =
        msmq_pattern_create(inicfg_get(&netdata_config, CONFIG_SECTION_PERFLIB_MSMQ, "queues to ignore", ""));
    max_individual_queues = inicfg_get_number(
        &netdata_config, CONFIG_SECTION_PERFLIB_MSMQ, "max individually charted queues", MSMQ_DEFAULT_INDIVIDUAL_QUEUES);
    if (max_individual_queues < 0)
        max_individual_queues = MSMQ_DEFAULT_INDIVIDUAL_QUEUES;

    msmq_queues = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct msmq_queue));

    dictionary_register_insert_callback(msmq_queues, msmq_queue_insert_cb, NULL);
    dictionary_register_delete_callback(msmq_queues, msmq_queue_delete_cb, NULL);
}

// The "Other (aggregated)" charts: one fixed chart per counter, summing the queues that are not charted individually.
static void msmq_chart_other(
    RRDSET **st,
    RRDDIM **rd,
    const char *chart_type,
    const char *id,
    const char *family,
    const char *context,
    const char *title,
    const char *units,
    int priority,
    uint64_t value,
    int update_every)
{
    if (unlikely(!*st)) {
        *st = rrdset_create_localhost(
            chart_type,
            id,
            NULL,
            family,
            context,
            title,
            units,
            PLUGIN_WINDOWS_NAME,
            "PerflibMSMQ",
            priority,
            update_every,
            RRDSET_TYPE_LINE);

        *rd = rrddim_add(*st, "queued", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        rrdlabels_add((*st)->rrdlabels, "queue", "Other (aggregated)", RRDLABEL_SRC_AUTO);
    }

    rrdset_isnot_obsolete___safe_from_collector_thread(*st);
    rrddim_set_by_pointer(*st, *rd, (collected_number)value);
    rrdset_done(*st);
}

static void msmq_queues_evict(usec_t now_ut, bool all)
{
    perflib_dictionary_remove_stale(msmq_queues, offsetof(struct msmq_queue, last_collected), now_ut, all);
}

static void msmq_other_charts_obsolete(void)
{
    msmq_chart_obsolete(&other_st_messages, &other_rd_messages);
    msmq_chart_obsolete(&other_st_bytes, &other_rd_bytes);
    msmq_chart_obsolete(&other_st_journal_messages, &other_rd_journal_messages);
    msmq_chart_obsolete(&other_st_journal_bytes, &other_rd_journal_bytes);
}

static void do_msmq(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    usec_t now_ut = now_monotonic_usec();
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "MSMQ Queue");
    if (!pObjectType) {
        // The query succeeded without the object, so no queues remain in this snapshot.
        msmq_queues_evict(0, true);
        msmq_other_charts_obsolete();
        return;
    }

    MSMQ_SAMPLE *samples = callocz(pObjectType->NumInstances > 0 ? (size_t)pObjectType->NumInstances : 1, sizeof(*samples));
    size_t samples_count = 0;
    size_t aggregated_queues = 0;
    bool complete = true;
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            complete = false;
            break;
        }

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            // Keep valid queue data from this cycle, but do not evict from an incomplete snapshot.
            complete = false;
            continue;
        }

        if (msmq_queue_skipped(windows_shared_buffer))
            continue;

        DICT_ITEM_CONST DICTIONARY_ITEM *item =
            dictionary_set_and_acquire_item(msmq_queues, windows_shared_buffer, NULL, sizeof(struct msmq_queue));
        if (!item) {
            complete = false;
            continue;
        }

        struct msmq_queue *mq = dictionary_acquired_item_value(item);
        mq->last_collected = now_ut;
        for (size_t c = 0; c < MSMQ_COUNTERS; c++)
            mq->counters[c].updated = perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &mq->counters[c]);

        samples[samples_count++] = (MSMQ_SAMPLE){ .item = item, .mq = mq };
    }

    // Sort before applying the cap so dictionary enumeration order cannot change chart selection.
    qsort(samples, samples_count, sizeof(*samples), msmq_sample_compare);

    size_t individual = 0;
    // Per counter, in msmq_queue_charts order: the sum over the aggregated queues, and whether all of them were read.
    uint64_t other[MSMQ_COUNTERS] = {0};
    bool other_ok[MSMQ_COUNTERS];
    for (size_t c = 0; c < MSMQ_COUNTERS; c++)
        other_ok[c] = complete;

    for (size_t i = 0; i < samples_count; i++) {
        MSMQ_SAMPLE *s = &samples[i];
        struct msmq_queue *mq = s->mq;
        const char *queue = dictionary_acquired_item_name(s->item);
        if (simple_pattern_matches(queues_to_chart, queue) && individual < (size_t)max_individual_queues) {
            individual++;
            struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .data = mq};
            perflib_instance_charts_collect(&msmq_queue_set, &mq->charts, queue, queue, &inst, update_every);
        } else {
            perflib_instance_charts_release(&mq->charts);
            aggregated_queues++;
            for (size_t c = 0; c < MSMQ_COUNTERS; c++) {
                if (mq->counters[c].updated)
                    other[c] += mq->counters[c].current.Data;
                else
                    other_ok[c] = false;
            }
        }
        dictionary_acquired_item_release(msmq_queues, s->item);
    }
    freez(samples);

    // The static Other charts are created lazily and obsolete when no queue is aggregated.
    if (aggregated_queues) {
        if (other_ok[MSMQ_ROW_MESSAGES])
            msmq_chart_other(
                &other_st_messages,
                &other_rd_messages,
                "msmq_queue_messages",
                "msmq_queue_aggregate_messages_total",
                "queues",
                "msmq.queue_messages",
                "MSMQ messages in other queues",
                "messages",
                PRIO_MSMQ_QUEUE_MESSAGES,
                other[MSMQ_ROW_MESSAGES],
                update_every);
        if (other_ok[MSMQ_ROW_BYTES])
            msmq_chart_other(
                &other_st_bytes,
                &other_rd_bytes,
                "msmq_queue_bytes",
                "msmq_queue_aggregate_bytes_total",
                "queues",
                "msmq.queue_bytes",
                "MSMQ bytes in other queues",
                "bytes",
                PRIO_MSMQ_QUEUE_BYTES,
                other[MSMQ_ROW_BYTES],
                update_every);
        if (other_ok[MSMQ_ROW_JOURNAL_MESSAGES])
            msmq_chart_other(
                &other_st_journal_messages,
                &other_rd_journal_messages,
                "msmq_queue_journal_messages",
                "msmq_queue_aggregate_journal_messages_total",
                "journal",
                "msmq.queue_journal_messages",
                "MSMQ messages in other journal queues",
                "messages",
                PRIO_MSMQ_JOURNAL_MESSAGES,
                other[MSMQ_ROW_JOURNAL_MESSAGES],
                update_every);
        if (other_ok[MSMQ_ROW_JOURNAL_BYTES])
            msmq_chart_other(
                &other_st_journal_bytes,
                &other_rd_journal_bytes,
                "msmq_queue_journal_bytes",
                "msmq_queue_aggregate_journal_bytes_total",
                "journal",
                "msmq.queue_journal_bytes",
                "MSMQ bytes in other journal queues",
                "bytes",
                PRIO_MSMQ_JOURNAL_BYTES,
                other[MSMQ_ROW_JOURNAL_BYTES],
                update_every);
    } else if (complete) {
        msmq_other_charts_obsolete();
    }

    // A failed name decode still allows fresh values, but cannot prove which queues disappeared.
    if (complete)
        msmq_queues_evict(now_ut, false);
}

int do_PerflibMSMQ(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    DWORD id = RegistryFindIDByName("MSMQ Queue");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    do_msmq(pDataBlock, update_every);

    return 0;
}

void do_PerflibMSMQ_cleanup(void)
{
    dictionary_destroy(msmq_queues);
    msmq_queues = NULL;
    simple_pattern_free(queues_to_chart);
    queues_to_chart = NULL;
    simple_pattern_free(queues_to_ignore);
    queues_to_ignore = NULL;
    msmq_other_charts_obsolete();
}

int perflib_msmq_unittest(void)
{
    static const struct {
        const char *ignore;
        const char *queue;
        bool skipped;
    } cases[] = {
        // the default keeps every queue except _Total
        { "", "host\\private$\\orders", false },
        { "", "_total", true },
        // raw Perflib paths, matched case-insensitively
        { "*dbsync-*", "host\\private$\\dbsync-0f9c2a1e-6c1b-4f7e-9a0d-3b2c1d4e5f60", true },
        { "*dbsync-*", "HOST\\PRIVATE$\\DBSYNC-7D3E", true },
        { "*dbsync-*", "host\\private$\\orders", false },
        // a pasted queue path, and an escaped comma inside a queue name
        { "host\\private$\\orders", "host\\private$\\orders", true },
        { "host\\private$\\a\\,b", "host\\private$\\a,b", true },
        { "host\\private$\\a\\,b", "host\\private$\\a", false },
        // the first matching pattern wins, so a negative pattern keeps an exception
        { "!*dbsync-keep,*dbsync-*", "host\\private$\\dbsync-keep", false },
        { "!*dbsync-keep,*dbsync-*", "host\\private$\\dbsync-2", true },
        // a negative-only list ignores nothing
        { "!*orders", "host\\private$\\billing", false },
        // pipes separate patterns too
        { "*orders|*billing", "host\\private$\\billing", true },
    };

    SIMPLE_PATTERN *previous_ignore = queues_to_ignore;
    int errors = 0;

    for (size_t i = 0; i < _countof(cases); i++) {
        queues_to_ignore = msmq_pattern_create(cases[i].ignore);
        bool skipped = msmq_queue_skipped(cases[i].queue);
        if (skipped != cases[i].skipped) {
            fprintf(
                stderr,
                "perflib msmq unittest: queues to ignore = '%s', queue '%s': expected skipped=%d, got %d\n",
                cases[i].ignore,
                cases[i].queue,
                cases[i].skipped,
                skipped);
            errors++;
        }
        simple_pattern_free(queues_to_ignore);
    }

    queues_to_ignore = previous_ignore;
    if (!errors)
        fprintf(stderr, "perflib msmq unittest: %zu cases passed\n", _countof(cases));
    return errors;
}
