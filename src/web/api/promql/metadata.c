// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"

#define PHYSICAL_REMOVED ((PROMQL_PHYSICAL *)(uintptr_t)1)

typedef struct {
    STRING *key, *value;
    char *mapped_key;
} LABEL_SOURCE;

struct promql_label_set {
    size_t references, count, capacity;
    netdata_promql_label_t *labels;
    LABEL_SOURCE *sources;
    netdata_promql_allocation_handle_t *borrowed;
    uint64_t borrowed_bytes;
    char *alias;
};

static void label_set_release(PROMQL_LABEL_SET *set) {
    if(!set || --set->references) return;
    for(size_t i = 0; i < set->count; i++) {
        string_freez(set->sources[i].key);
        string_freez(set->sources[i].value);
        promql_free(set->sources[i].mapped_key);
    }
    if(set->borrowed) netdata_promql_allocation_release(set->borrowed);
    promql_free(set->sources);
    promql_free(set->labels);
    promql_free(set->alias);
    promql_free(set);
}

int promql_label_compare(netdata_promql_bytes_t a, netdata_promql_bytes_t b) {
    size_t common = (size_t)MIN(a.len, b.len);
    int comparison = common ? memcmp(a.data, b.data, common) : 0;
    return comparison ? comparison : (a.len > b.len) - (a.len < b.len);
}

static void label_heap(netdata_promql_label_t *labels, size_t root, size_t count) {
    while(root < count / 2) {
        size_t child = 2 * root + 1;
        if(child + 1 < count && promql_label_compare(labels[child].name, labels[child + 1].name) < 0) child++;
        if(promql_label_compare(labels[root].name, labels[child].name) >= 0) break;
        SWAP(labels[root], labels[child]);
        root = child;
    }
}

void promql_labels_sort(netdata_promql_label_t *labels, size_t count) {
    for(size_t root = count / 2; root; root--) label_heap(labels, root - 1, count);
    for(size_t remaining = count; remaining > 1; remaining--) {
        SWAP(labels[0], labels[remaining - 1]);
        label_heap(labels, 0, remaining - 1);
    }
}

uint32_t promql_provider_error(PROMQL_PROVIDER_CONTEXT *context, const char *message,
                               netdata_promql_bytes_t *error) {
    snprintfz(context->error, sizeof(context->error) - 1, "%s", message);
    *error = promql_bytes(context->error);
    return NETDATA_PROMQL_PROVIDER_ERROR;
}

PROMQL_HOST *promql_host_acquire(PROMQL_PROVIDER_QUERY *query, RRDHOST *host,
                                 const netdata_promql_accounting_context_t *account, bool *busy, bool *unavailable) {
    *busy = false;
    *unavailable = false;
    for(PROMQL_HOST *owner = query->hosts; owner; owner = owner->next) {
        if(owner->host != host) continue;
        owner->references++;
        return owner;
    }
    RRD_CONTEXT_LOAD_STATE state = rrdcontext_promql_host_try_acquire(host);
    if(state != RRD_CONTEXT_LOAD_COMPLETE) {
        *unavailable = state == RRD_CONTEXT_LOAD_UNAVAILABLE;
        *busy = !*unavailable;
        return NULL;
    }
    PROMQL_HOST *owner = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*owner));
    if(!owner) { rrdcontext_promql_host_release(host); return NULL; }
    owner->host = host;
    for(uint32_t tier = 0; tier < RRD_STORAGE_TIERS; tier++)
        if(host->db[tier].mode == RRD_DB_MODE_DBENGINE && host->db[tier].si)
            owner->tier_count = tier + 1;
    owner->references = 1;
    owner->next = query->hosts;
    query->hosts = owner;
    return owner;
}

void promql_host_release(PROMQL_PROVIDER_QUERY *query, PROMQL_HOST *host) {
    if(!host || --host->references) return;
    PROMQL_HOST **previous = &query->hosts;
    while(*previous != host) previous = &(*previous)->next;
    *previous = host->next;
    label_set_release(host->labels);
    rrdcontext_promql_host_release(host->host);
    promql_free(host);
}

static size_t physical_hash(RRDHOST *host, const nd_uuid_t uuid) {
    uint64_t hash = (uint64_t)(uintptr_t)host ^ UINT64_C(14695981039346656037);
    for(size_t i = 0; i < sizeof(nd_uuid_t); i++) hash = (hash ^ uuid[i]) * UINT64_C(1099511628211);
    return (size_t)(hash ^ (hash >> 32));
}

static size_t physical_slot(PROMQL_PROVIDER_QUERY *query, RRDHOST *host, const nd_uuid_t uuid) {
    size_t slot = physical_hash(host, uuid) & (query->capacity - 1), removed = SIZE_MAX;
    for(;;) {
        PROMQL_PHYSICAL *item = query->physical[slot];
        if(!item) return removed == SIZE_MAX ? slot : removed;
        if(item == PHYSICAL_REMOVED) { if(removed == SIZE_MAX) removed = slot; }
        else if(item->host->host == host && nd_uuid_eq(item->uuid, uuid)) return slot;
        slot = (slot + 1) & (query->capacity - 1);
    }
}

static bool physical_capacity(PROMQL_PROVIDER_QUERY *query, const netdata_promql_accounting_context_t *account) {
    if(query->capacity && query->used + query->tombstones < query->capacity / 2) return true;
    size_t capacity = query->capacity ? query->capacity : 16;
    if(query->used >= capacity / 4) {
        if(capacity > SIZE_MAX / 2) return false;
        capacity *= 2;
    }
    if(capacity > SIZE_MAX / sizeof(*query->physical)) return false;
    PROMQL_PHYSICAL **slots = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                           capacity * sizeof(*slots));
    if(!slots) return false;
    PROMQL_PHYSICAL **previous = query->physical;
    size_t old_capacity = query->capacity;
    query->physical = slots;
    query->capacity = capacity;
    query->tombstones = 0;
    for(size_t i = 0; i < old_capacity; i++) {
        PROMQL_PHYSICAL *item = previous[i];
        if(item && item != PHYSICAL_REMOVED)
            slots[physical_slot(query, item->host->host, item->uuid)] = item;
    }
    promql_free(previous);
    return true;
}

static void physical_destroy(PROMQL_PHYSICAL *physical) {
    for(uint32_t tier = 0; tier < physical->host->tier_count; tier++) {
        rrdeng_read_unfreeze_metric(&physical->promises[tier]);
        if(physical->metrics[tier]) rrdeng_metric_release((STORAGE_METRIC_HANDLE *)physical->metrics[tier]);
    }
    label_set_release(physical->chart_labels);
    label_set_release(physical->host_labels);
    string_freez(physical->dimension_id);
    string_freez(physical->dimension_name);
    if(physical->dimension_view) netdata_promql_allocation_release(physical->dimension_view);
    promql_checkpoints_free(physical->checkpoints);
    promql_host_release(physical->query, physical->host);
    promql_free(physical);
}

void promql_physical_release(PROMQL_PHYSICAL *physical) {
    if(!physical || --physical->references) return;
    PROMQL_PROVIDER_QUERY *query = physical->query;
    size_t slot = physical_slot(query, physical->host->host, physical->uuid);
    internal_fatal(query->physical[slot] != physical, "PromQL physical descriptor is not indexed");
    query->physical[slot] = PHYSICAL_REMOVED;
    query->used--;
    query->tombstones++;
    physical_destroy(physical);
}

typedef struct {
    const char *key;
    STRING *value;
    const char *raw_value;
} FIXED_LABEL;

typedef struct {
    PROMQL_LABEL_SET *set;
    PROMQL_READ_FRAME *frame;
    size_t position;
    bool host, compare;
} LABEL_WALK;

static bool visit_label(LABEL_WALK *walk, const char *prefix, const char *name, STRING *key,
                        STRING *value, const char *raw_value) {
    PROMQL_LABEL_SET *set = walk->set;
    if(walk->compare) {
        // Fixed fields have a fixed position. The sole raw value is the guarded host's immutable GUID.
        if(walk->position >= set->count) return false;
        LABEL_SOURCE *known = &set->sources[walk->position++];
        return known->key == key && known->value == value;
    }

    const netdata_promql_accounting_context_t *account = walk->frame->account;
    const char *text = value ? string2str(value) : raw_value ? raw_value : "";
    size_t prefix_len = strlen(prefix), key_len = strlen(name), value_len = strlen(text);
    if(prefix_len >= UINT32_C(16777216) || key_len >= UINT32_C(16777216) - prefix_len ||
       value_len >= UINT32_C(16777216)) return false;
    // A prefixed key is owned by the query. Only its value is exposed as a borrowed view.
    uint64_t borrowed = (uint64_t)value_len + 1 + (prefix_len ? 0 : key_len + 1);
    if(borrowed > UINT64_MAX - set->borrowed_bytes) return false;
    if(set->count == set->capacity) {
        size_t capacity = set->capacity ? set->capacity * 2 : 8;
        if(capacity < set->capacity || capacity > SIZE_MAX / sizeof(*set->labels) ||
           capacity > SIZE_MAX / sizeof(*set->sources)) return false;
        void *labels = set->labels ? promql_resize(account, set->labels, capacity * sizeof(*set->labels)) :
            promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, capacity * sizeof(*set->labels));
        if(!labels) return false;
        set->labels = labels;
        void *sources = set->sources ? promql_resize(account, set->sources, capacity * sizeof(*set->sources)) :
            promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, capacity * sizeof(*set->sources));
        if(!sources) return false;
        set->sources = sources;
        set->capacity = capacity;
    }

    char *mapped = NULL;
    if(prefix_len) {
        mapped = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, prefix_len + key_len + 1);
        if(!mapped) return false;
        memcpy(mapped, prefix, prefix_len);
        memcpy(mapped + prefix_len, name, key_len + 1);
    }
    if(netdata_promql_allocation_resize(set->borrowed, set->borrowed_bytes + borrowed) != NETDATA_PROMQL_OK) {
        promql_free(mapped);
        return false;
    }
    set->borrowed_bytes += borrowed;
    set->sources[set->count] = (LABEL_SOURCE){string_dup(key), string_dup(value), mapped};
    set->labels[set->count++] = (netdata_promql_label_t){promql_bytes(mapped ? mapped : name),
                                                         {(const uint8_t *)text, value_len}};
    return true;
}

static int visit_dynamic_label(STRING *key, STRING *value, RRDLABEL_SRC source __maybe_unused, void *data) {
    LABEL_WALK *walk = data;
    if(!promql_read_poll(walk->frame)) return -1;
    const char *name = string2str(key);
    const char *prefix = walk->host ? "netdata_host_label_" :
        (!strncmp(name, "netdata_", sizeof("netdata_") - 1) || !strcmp(name, "__name__")) ? "netdata_chart_label_" : "";
    return visit_label(walk, prefix, name, key, value, NULL) ? 0 : -1;
}

static bool walk_labels(LABEL_WALK *walk, const FIXED_LABEL *fixed, size_t count, RRDLABELS *labels) {
    for(size_t i = 0; i < count; i++)
        if(!visit_label(walk, "", fixed[i].key, NULL, fixed[i].value, fixed[i].raw_value)) return false;
    return rrdlabels_walkthrough_read_string(labels, visit_dynamic_label, walk) >= 0;
}

static PROMQL_LABEL_SET *acquire_labels(PROMQL_LABEL_SET **current, PROMQL_READ_FRAME *frame,
                                        const FIXED_LABEL *fixed, size_t count, RRDLABELS *labels,
                                        bool host, bool *duplicate) {
    if(*current) {
        LABEL_WALK compare = {.set = *current, .frame = frame, .host = host, .compare = true};
        if(walk_labels(&compare, fixed, count, labels) && compare.position == (*current)->count) {
            (*current)->references++;
            return *current;
        }
        if(frame->interrupted != NETDATA_PROMQL_OK) return NULL;
    }

    PROMQL_LABEL_SET *set = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*set));
    if(!set) return NULL;
    set->references = 1;
    if(netdata_promql_allocation_acquire(frame->account, NETDATA_PROMQL_MEMORY_BORROWED_VIEW,
                                         0, &set->borrowed) != NETDATA_PROMQL_OK) goto fail;
    LABEL_WALK build = {.set = set, .frame = frame, .host = host};
    if(!walk_labels(&build, fixed, count, labels)) goto fail;
    promql_labels_sort(set->labels, set->count);
    for(size_t i = 1; i < set->count; i++) {
        if(promql_label_compare(set->labels[i - 1].name, set->labels[i].name)) continue;
        *duplicate = true;
        goto fail;
    }
    if(!host) {
        const char *name = string2str(fixed[0].value);
        size_t bytes = strlen(name) + 1;
        set->alias = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, bytes);
        if(!set->alias) goto fail;
        prometheus_rrdlabels_sanitize_name(set->alias, name, bytes);
    }
    label_set_release(*current);
    *current = set;
    set->references++;
    return set;
fail:
    label_set_release(set);
    return NULL;
}

static bool bytes_equal(netdata_promql_bytes_t bytes, const char *text) {
    return !promql_label_compare(bytes, promql_bytes(text));
}

bool promql_selection_prefilters(PROMQL_SELECTION *selection, netdata_promql_matchers_t matchers,
                                 const netdata_promql_accounting_context_t *account) {
    size_t count = 0;
    for(uint64_t i = 0; i < matchers.len; i++) {
        const netdata_promql_matcher_t *matcher = &matchers.data[i];
        if(matcher->kind <= NETDATA_PROMQL_MATCH_NOT_EQUAL &&
           (bytes_equal(matcher->name, "__name__") || bytes_equal(matcher->name, "netdata_context") ||
            bytes_equal(matcher->name, "netdata_host_id") || bytes_equal(matcher->name, "netdata_dimension_id") ||
            bytes_equal(matcher->name, "netdata_dimension_name"))) count++;
    }
    if(count > SIZE_MAX / sizeof(*selection->prefilters)) return false;
    if(!count) return true;
    selection->prefilters = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, count * sizeof(*selection->prefilters));
    if(!selection->prefilters) return false;
    for(uint64_t i = 0; i < matchers.len; i++) {
        const netdata_promql_matcher_t *matcher = &matchers.data[i];
        if(matcher->kind > NETDATA_PROMQL_MATCH_NOT_EQUAL ||
           !(bytes_equal(matcher->name, "__name__") || bytes_equal(matcher->name, "netdata_context") ||
             bytes_equal(matcher->name, "netdata_host_id") || bytes_equal(matcher->name, "netdata_dimension_id") ||
             bytes_equal(matcher->name, "netdata_dimension_name"))) continue;
        netdata_promql_matcher_t *copy = &selection->prefilters[selection->prefilter_count++];
        copy->kind = matcher->kind;
        copy->name.data = (uint8_t *)promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, (size_t)matcher->name.len);
        // A sanitized metric name cannot contain a dot. Names such as
        // a_b can refer to both a_b and a.b and still need the full walk.
        bool indexed = !selection->catalogue.exact_context && matcher->kind == NETDATA_PROMQL_MATCH_EQUAL &&
                       matcher->value.len && matcher->value.len <= RRD_ID_LENGTH_MAX &&
                       !memchr(matcher->value.data, 0, matcher->value.len) &&
                       (bytes_equal(matcher->name, "netdata_context") ||
                        (bytes_equal(matcher->name, "__name__") && memchr(matcher->value.data, '.', matcher->value.len)));
        if(matcher->value.len > SIZE_MAX - (size_t)indexed) return false;
        uint8_t *value = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, (size_t)matcher->value.len + indexed);
        copy->value.data = value;
        if(!copy->name.data || !copy->value.data) return false;
        memcpy((void *)copy->name.data, matcher->name.data, (size_t)matcher->name.len);
        if(matcher->value.len) memcpy(value, matcher->value.data, (size_t)matcher->value.len);
        if(indexed) {
            value[matcher->value.len] = 0;
            selection->catalogue.exact_context = (const char *)value;
        }
        copy->name.len = matcher->name.len;
        copy->value.len = matcher->value.len;
    }
    return true;
}

static bool context_prefilter(PROMQL_SELECTION *selection, STRING *context_id,
                               const netdata_promql_accounting_context_t *account, bool *failed) {
    unsigned names = 3;
    char local_alias[RRD_ID_LENGTH_MAX + 1];
    char *alias = NULL;
    for(size_t i = 0; i < selection->prefilter_count; i++) {
        netdata_promql_matcher_t matcher = selection->prefilters[i];
        if(bytes_equal(matcher.name, "__name__")) {
            const char *name = string2str(context_id);
            if(!alias) {
                size_t bytes = strlen(name) + 1;
                alias = bytes <= sizeof(local_alias) ? local_alias :
                    promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, bytes);
                if(!alias) { *failed = true; return false; }
                prometheus_rrdlabels_sanitize_name(alias, name, bytes);
            }
            bool exact = bytes_equal(matcher.value, name), alternate = bytes_equal(matcher.value, alias);
            if(matcher.kind == NETDATA_PROMQL_MATCH_NOT_EQUAL) { exact = !exact; alternate = !alternate; }
            names &= (exact ? 1U : 0U) | (alternate ? 2U : 0U);
        }
        else if(bytes_equal(matcher.name, "netdata_context") || bytes_equal(matcher.name, "netdata_host_id")) {
            const char *value = bytes_equal(matcher.name, "netdata_context") ? string2str(context_id) :
                selection->host->host->machine_guid;
            bool equal = bytes_equal(matcher.value, value);
            if(equal != (matcher.kind == NETDATA_PROMQL_MATCH_EQUAL)) names = 0;
        }
        if(!names) break;
    }
    if(alias != local_alias) promql_free(alias);
    return names != 0;
}

static bool dimension_prefilter(PROMQL_SELECTION *selection, const RRDCONTEXT_PROMQL_METRIC_VIEW *metric) {
    for(size_t i = 0; i < selection->prefilter_count; i++) {
        netdata_promql_matcher_t matcher = selection->prefilters[i];
        const char *value;
        if(bytes_equal(matcher.name, "netdata_dimension_id")) value = string2str(metric->dimension_id);
        else if(bytes_equal(matcher.name, "netdata_dimension_name")) value = string2str(metric->dimension_name);
        else continue;
        if(bytes_equal(matcher.value, value) != (matcher.kind == NETDATA_PROMQL_MATCH_EQUAL)) return false;
    }
    return true;
}

static PROMQL_PHYSICAL *physical_create(PROMQL_SELECTION *selection, PROMQL_READ_FRAME *frame,
                                        uint32_t *status, netdata_promql_bytes_t *error) {
    PROMQL_PROVIDER_QUERY *query = selection->query;
    RRDCONTEXT_PROMQL_CURSOR *catalogue = &selection->catalogue;
    RRDHOST *host = selection->host->host;
    for(;;) {
        if(!promql_read_poll(frame)) { *status = frame->interrupted; return NULL; }
        RRDCONTEXT_PROMQL_METRIC_VIEW metric;
        if(!rrdcontext_promql_metric_lock(catalogue, &metric)) {
            *status = promql_provider_error(query->context, "metric metadata changed during selection", error);
            return NULL;
        }
        if(query->capacity) {
            PROMQL_PHYSICAL *known = query->physical[physical_slot(query, host, metric.uuid)];
            if(known && known != PHYSICAL_REMOVED) {
                known->references++;
                rrdcontext_promql_metric_unlock(catalogue);
                return known;
            }
        }
        if(!dimension_prefilter(selection, &metric)) {
            rrdcontext_promql_metric_unlock(catalogue);
            return NULL;
        }
        if(!selection->names_only && metric.needs_labels) {
            rrdcontext_promql_metric_unlock(catalogue);
            if(!rrdcontext_promql_load_labels(catalogue, promql_read_poll, frame)) {
                *status = frame->interrupted != NETDATA_PROMQL_OK ? frame->interrupted :
                    promql_provider_error(query->context, "cannot load archived chart labels into contexts", error);
                return NULL;
            }
            continue;
        }
        // Published retention promises are linked by address until the last alias closes.
        uint32_t tiers = selection->host->tier_count;
        size_t bytes = sizeof(PROMQL_PHYSICAL) + tiers * sizeof(RRDENG_READ_PROMISE);
        PROMQL_PHYSICAL *physical = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, bytes);
        if(!physical) {
            rrdcontext_promql_metric_unlock(catalogue);
            *status = promql_provider_error(query->context, "cannot account metric metadata", error);
            return NULL;
        }
        physical->query = query;
        physical->host = selection->host;
        physical->host->references++;
        physical->references = 1;
        memcpy(physical->uuid, metric.uuid, sizeof(metric.uuid));
        physical->incremental = metric.incremental;
        const FIXED_LABEL chart[] = {{"netdata_context", metric.context_id, NULL},
                                     {"netdata_chart_id", metric.chart_id, NULL},
                                     {"netdata_chart_name", metric.chart_name, NULL},
                                     {"netdata_units", metric.units, NULL}};
        bool duplicate = false;
        physical->chart_labels = acquire_labels(&selection->chart_labels, frame, chart,
            selection->names_only ? 1 : sizeof(chart) / sizeof(chart[0]), selection->names_only ? NULL : metric.chart_labels,
            false, &duplicate);
        bool copied = physical->chart_labels != NULL;
        if(copied && !selection->names_only) {
            size_t id_len = string_strlen(metric.dimension_id), name_len = string_strlen(metric.dimension_name);
            uint64_t bytes = (uint64_t)id_len + name_len + sizeof("netdata_dimension_id") + sizeof("netdata_dimension_name") + 2;
            copied = id_len < UINT32_C(16777216) && name_len < UINT32_C(16777216) &&
                netdata_promql_allocation_acquire(frame->account, NETDATA_PROMQL_MEMORY_BORROWED_VIEW,
                                                  bytes, &physical->dimension_view) == NETDATA_PROMQL_OK;
            if(copied) {
                physical->dimension_id = string_dup(metric.dimension_id);
                physical->dimension_name = string_dup(metric.dimension_name);
            }
        }
        rrdcontext_promql_metric_unlock(catalogue);
        if(!copied) {
            physical_destroy(physical);
            *status = frame->interrupted != NETDATA_PROMQL_OK ? frame->interrupted :
                promql_provider_error(query->context, duplicate ? "duplicate mapped label name" : "cannot copy metric metadata", error);
            return NULL;
        }
        if(!selection->names_only) {
            RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
            const FIXED_LABEL host_labels[] = {{"netdata_host_id", NULL, host->machine_guid},
                                               {"netdata_host_name", identity.hostname, NULL}};
            physical->host_labels = acquire_labels(&selection->host->labels, frame, host_labels,
                sizeof(host_labels) / sizeof(host_labels[0]), host->rrdlabels, true, &duplicate);
            rrdhost_identity_release(&identity);
            if(!physical->host_labels) {
                physical_destroy(physical);
                *status = frame->interrupted != NETDATA_PROMQL_OK ? frame->interrupted :
                    promql_provider_error(query->context, duplicate ? "duplicate mapped label name" : "cannot copy host labels", error);
                return NULL;
            }
        }
        for(uint32_t tier = 0; tier < tiers; tier++)
            if((!query->context->tier_forced || tier == query->context->forced_tier) &&
               host->db[tier].mode == RRD_DB_MODE_DBENGINE && host->db[tier].si)
                physical->metrics[tier] = (METRIC *)rrdeng_metric_get_by_uuid(host->db[tier].si, &physical->uuid);
        const RRDENG_READ_RESOLUTION *resolution = NULL;
        if(query->resolution.max_cadence && (!query->resolution_counter || physical->incremental) &&
           (!query->resolution_average || !physical->incremental))
            resolution = &query->resolution;
        RRDENG_READ_OPERATION operation = {.context = frame, .poll = promql_read_poll, .acquire = promql_read_acquire};
        RRDENG_READ_ERROR failure;
        if(!rrdeng_read_freeze_tiers(physical->metrics, tiers, physical->promises,
                                   query->first, query->last, physical->incremental, resolution, physical->spans, &physical->span_count,
                                   &operation, &failure)) {
            physical_destroy(physical);
            *status = promql_storage_error(query->context, frame, failure, error);
            return NULL;
        }
        if(!physical->span_count) { physical_destroy(physical); return NULL; }
        if(!physical_capacity(query, frame->account)) {
            physical_destroy(physical);
            *status = promql_provider_error(query->context, "cannot account metric index", error);
            return NULL;
        }
        size_t slot = physical_slot(query, host, physical->uuid);
        if(query->physical[slot] == PHYSICAL_REMOVED) query->tombstones--;
        query->physical[slot] = physical;
        query->used++;
        return physical;
    }
}

static void *traverse_start(struct dictionary_foreach *iterator, DICTIONARY *dictionary) {
    *iterator = (struct dictionary_foreach){.dict = dictionary, .rw = DICTIONARY_LOCK_READ};
    void *value = dictionary_foreach_start_rw(iterator);
    dictionary_foreach_unlock(iterator);
    return value;
}

static void *traverse_next(struct dictionary_foreach *iterator) {
    void *value = dictionary_foreach_next(iterator);
    dictionary_foreach_unlock(iterator);
    return value;
}

static RRDHOST *scoped_host(PROMQL_PROVIDER_CONTEXT *context) {
    switch(context->scope) {
        case PROMQL_HOST_GUID: return rrdhost_find_by_guid(context->host);
        case PROMQL_HOST_NODE: return rrdhost_find_by_node_id(context->host);
        case PROMQL_HOST_NAME: return rrdhost_find_by_hostname(context->host);
        default: return NULL;
    }
}

static uint32_t selection_host(PROMQL_SELECTION *selection, PROMQL_READ_FRAME *frame, netdata_promql_bytes_t *error) {
    PROMQL_PROVIDER_QUERY *query = selection->query;
    uint32_t status = promql_read_status(frame);
    if(status != NETDATA_PROMQL_OK) return status;
    if(unlikely(exit_initiated_get()))
        return promql_provider_error(query->context, "host metadata selection interrupted by shutdown", error);
    rrd_rdlock();
    RRDHOST *host;
    if(query->context->scope != PROMQL_FLEET) {
        host = selection->scoped_done ? NULL : scoped_host(query->context);
    }
    else if(!selection->hosts_started) {
        host = traverse_start(&selection->hosts, rrdhost_root_index);
        selection->hosts_started = true;
    }
    else host = traverse_next(&selection->hosts);
    for(;;) {
        if(!host) { rrd_rdunlock(); return NETDATA_PROMQL_END; }
        // A dictionary item retains its name, but the global lookup retains the host until its guard is acquired.
        if(query->context->scope == PROMQL_FLEET && rrdhost_find_by_guid(selection->hosts.name) != host) {
            host = traverse_next(&selection->hosts);
            continue;
        }
        bool busy, unavailable;
        selection->host = promql_host_acquire(query, host, frame->account, &busy, &unavailable);
        if(!busy) {
            selection->scoped_done = true;
            rrd_rdunlock();
            if(!selection->host) return promql_provider_error(query->context, unavailable ?
                "initial host metadata load is unavailable" : "cannot account host reference", error);
            return NETDATA_PROMQL_OK;
        }
        rrd_rdunlock();
        status = promql_read_status(frame);
        if(status != NETDATA_PROMQL_OK) return status;
        sleep_usec(1000);
        rrd_rdlock();
        host = query->context->scope == PROMQL_FLEET ? rrdhost_find_by_guid(selection->hosts.name) : scoped_host(query->context);
    }
}

static const char *physical_name(const PROMQL_PHYSICAL *physical) {
    return string2str(physical->chart_labels->sources[0].value);
}

static PROMQL_SERIES *series_create(PROMQL_PHYSICAL *physical, bool alias,
                                    const netdata_promql_accounting_context_t *account) {
    PROMQL_LABEL_SET *chart = physical->chart_labels, *host = physical->host_labels;
    size_t count = chart->count + 1 + (host ? host->count + 2 : 0);
    if(count > (SIZE_MAX - sizeof(PROMQL_SERIES)) / sizeof(netdata_promql_label_t)) return NULL;
    PROMQL_SERIES *series = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                          sizeof(*series) + count * sizeof(*series->labels));
    if(!series) return NULL;
    series->physical = physical;
    series->label_count = count;
    netdata_promql_label_t *next = series->labels;
    memcpy(next, chart->labels, chart->count * sizeof(*next));
    next += chart->count;
    if(host) {
        memcpy(next, host->labels, host->count * sizeof(*next));
        next += host->count;
        *next++ = (netdata_promql_label_t){promql_bytes("netdata_dimension_id"), promql_bytes(string2str(physical->dimension_id))};
        *next++ = (netdata_promql_label_t){promql_bytes("netdata_dimension_name"), promql_bytes(string2str(physical->dimension_name))};
    }
    *next = (netdata_promql_label_t){promql_bytes("__name__"), promql_bytes(alias ? chart->alias : physical_name(physical))};
    promql_labels_sort(series->labels, count);
    return series;
}

static uint32_t describe_instance(PROMQL_PROVIDER_CONTEXT *context, RRDCONTEXT_PROMQL_CURSOR *catalogue,
                                  const char *name, const char *alias, netdata_promql_bytes_t wanted,
                                  PROMQL_READ_FRAME *frame, PROMQL_DESCRIPTION_VISITOR visit, void *data,
                                  netdata_promql_bytes_t *error) {
    RRDCONTEXT_PROMQL_DESCRIPTION fields;
    if(!rrdcontext_promql_description(catalogue, promql_read_poll, frame, &fields)) return frame->interrupted;
    unsigned types = (fields.counter ? 1U : 0U) | (fields.gauge ? 2U : 0U);
    if(!types) return NETDATA_PROMQL_OK;
    uint32_t status = NETDATA_PROMQL_OK;
    PROMQL_DESCRIPTION description = {.help = promql_bytes(string2str(fields.title)), .unit = promql_bytes(string2str(fields.units))};
    netdata_promql_allocation_handle_t *view = NULL;
    uint64_t bytes = (uint64_t)strlen(name) + 1;
    bool measured = description.help.len < UINT64_MAX - bytes;
    if(measured) bytes += description.help.len + 1;
    measured = measured && description.unit.len < UINT64_MAX - bytes;
    if(measured) bytes += description.unit.len + 1;
    if(!measured || netdata_promql_allocation_acquire(frame->account, NETDATA_PROMQL_MEMORY_BORROWED_VIEW,
           bytes, &view) != NETDATA_PROMQL_OK)
        status = promql_provider_error(context, "cannot account metric description", error);
    const char *names[] = {name, alias};
    for(size_t i = 0; status == NETDATA_PROMQL_OK && i < 2; i++) {
        if((i && !strcmp(name, alias)) || (wanted.len && !bytes_equal(wanted, names[i]))) continue;
        description.name = promql_bytes(names[i]);
        for(unsigned type = 1; status == NETDATA_PROMQL_OK && type <= 2; type <<= 1) {
            if(!(types & type)) continue;
            if(!promql_read_poll(frame)) { status = frame->interrupted; break; }
            description.type = promql_bytes(type == 1 ? "counter" : "gauge");
            status = visit(data, &description, frame, error);
        }
    }
    if(view) netdata_promql_allocation_release(view);
    string_freez(fields.title); string_freez(fields.units);
    return status;
}

uint32_t promql_metadata_describe(PROMQL_PROVIDER_CONTEXT *context, netdata_promql_bytes_t metric,
                                  PROMQL_READ_FRAME *frame, PROMQL_DESCRIPTION_VISITOR visit, void *data,
                                  netdata_promql_bytes_t *error) {
    PROMQL_PROVIDER_QUERY query = {.context = context};
    PROMQL_SELECTION *selection = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*selection));
    if(!selection) return promql_provider_error(context, "cannot account metadata traversal", error);
    selection->query = &query;
    char *alias = NULL;
    uint32_t status;
    while((status = selection_host(selection, frame, error)) == NETDATA_PROMQL_OK) {
        RRDHOST *host = selection->host->host;
        status = promql_read_status(frame);
        if(status != NETDATA_PROMQL_OK) goto done;
        RRDCONTEXT_PROMQL_ITEM item = rrdcontext_promql_next(&selection->catalogue, host, RRDCONTEXT_PROMQL_CONTEXT);
        while(item.level != RRDCONTEXT_PROMQL_END) {
            const char *name = string2str(item.context_id);
            RRDCONTEXT_PROMQL_LEVEL deepest = RRDCONTEXT_PROMQL_CONTEXT;
            if(!item.deleted) {
                size_t bytes = strlen(name) + 1;
                alias = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, bytes);
                if(!alias) { status = promql_provider_error(context, "cannot account metric alias", error); goto done; }
                prometheus_rrdlabels_sanitize_name(alias, name, bytes);
                if(!metric.len || bytes_equal(metric, name) || bytes_equal(metric, alias))
                    deepest = RRDCONTEXT_PROMQL_INSTANCE;
            }
            // The context owns the name until this walk reaches the next context.
            for(;;) {
                status = promql_read_status(frame);
                if(status != NETDATA_PROMQL_OK) goto done;
                item = rrdcontext_promql_next(&selection->catalogue, host, deepest);
                if(item.level != RRDCONTEXT_PROMQL_INSTANCE) break;
                if(item.deleted) continue;
                status = describe_instance(context, &selection->catalogue, name, alias, metric, frame, visit, data, error);
                if(status != NETDATA_PROMQL_OK) goto done;
            }
            promql_free(alias);
            alias = NULL;
        }
        promql_host_release(&query, selection->host); selection->host = NULL;
    }
    if(status == NETDATA_PROMQL_END) status = NETDATA_PROMQL_OK;
done:
    promql_free(alias);
    promql_selection_destroy(selection);
    return status;
}

uint32_t promql_metadata_next(PROMQL_SELECTION *selection, PROMQL_READ_FRAME *frame,
                              netdata_promql_series_open_t *out, netdata_promql_bytes_t *error) {
    if(selection->query->empty) return NETDATA_PROMQL_END;
    PROMQL_PROVIDER_CONTEXT *owner = selection->query->context;
    PROMQL_SELECTION_STATS *stats = owner->selection_stats;
    if(selection->pending_alias) {
        PROMQL_PHYSICAL *physical = selection->pending_alias;
        selection->pending_alias = NULL;
        PROMQL_SERIES *series = series_create(physical, true, frame->account);
        if(!series) {
            promql_physical_release(physical);
            return promql_provider_error(selection->query->context, "cannot account series alias", error);
        }
        *out = (netdata_promql_series_open_t){series, {series->labels, series->label_count}};
        if(stats) promql_provider_count(owner, &stats->aliases_emitted, 1);
        return NETDATA_PROMQL_OK;
    }
    RRDCONTEXT_PROMQL_LEVEL deepest = selection->context_represented ? RRDCONTEXT_PROMQL_CONTEXT : RRDCONTEXT_PROMQL_METRIC;
    selection->context_represented = false;
    for(;;) {
        if(!promql_read_poll(frame)) return frame->interrupted;
        if(!selection->host) {
            uint32_t status = selection_host(selection, frame, error);
            if(status != NETDATA_PROMQL_OK) return status;
        }
        RRDCONTEXT_PROMQL_ITEM item = rrdcontext_promql_next(&selection->catalogue, selection->host->host, deepest);
        deepest = RRDCONTEXT_PROMQL_METRIC;
        if(item.level == RRDCONTEXT_PROMQL_END) {
            label_set_release(selection->chart_labels);
            selection->chart_labels = NULL;
            promql_host_release(selection->query, selection->host);
            selection->host = NULL;
            continue;
        }
        if(item.level == RRDCONTEXT_PROMQL_CONTEXT) {
            if(stats) promql_provider_count(owner, &stats->contexts_visited, 1);
            bool failed = false;
            if(!context_prefilter(selection, item.context_id, frame->account, &failed)) {
                if(failed) return promql_provider_error(owner, "cannot account metric-name prefilter", error);
                deepest = RRDCONTEXT_PROMQL_CONTEXT;
            }
            else if(stats) {
                promql_provider_count(owner, &stats->contexts_admitted, 1);
                selection->context_selected = false;
            }
            continue;
        }
        if(item.level == RRDCONTEXT_PROMQL_INSTANCE) {
            label_set_release(selection->chart_labels);
            selection->chart_labels = NULL;
            if(stats) {
                promql_provider_count(owner, &stats->instances_visited, 1);
                selection->instance_selected = false;
            }
            continue;
        }
        uint32_t status = NETDATA_PROMQL_OK;
        if(stats) promql_provider_count(owner, &stats->metrics_visited, 1);
        PROMQL_PHYSICAL *physical = physical_create(selection, frame, &status, error);
        if(status != NETDATA_PROMQL_OK) return status;
        if(!physical) continue;
        selection->context_represented = selection->names_only;
        PROMQL_SERIES *series = series_create(physical, false, frame->account);
        if(!series) {
            promql_physical_release(physical);
            return promql_provider_error(selection->query->context, "cannot account series labels", error);
        }
        if(strcmp(physical_name(physical), physical->chart_labels->alias)) {
            physical->references++;
            selection->pending_alias = physical;
        }
        if(stats) {
            promql_provider_count(owner, &stats->metrics_selected, 1);
            if(!selection->context_selected) promql_provider_count(owner, &stats->contexts_selected, 1);
            if(!selection->instance_selected) promql_provider_count(owner, &stats->instances_selected, 1);
            selection->context_selected = selection->instance_selected = true;
        }
        *out = (netdata_promql_series_open_t){series, {series->labels, series->label_count}};
        return NETDATA_PROMQL_OK;
    }
}

void promql_selection_destroy(PROMQL_SELECTION *selection) {
    if(selection->pending_alias) promql_physical_release(selection->pending_alias);
    label_set_release(selection->chart_labels);
    rrdcontext_promql_close(&selection->catalogue);
    if(selection->hosts_started) dictionary_foreach_done(&selection->hosts);
    promql_host_release(selection->query, selection->host);
    for(size_t i = 0; i < selection->prefilter_count; i++) {
        promql_free((void *)selection->prefilters[i].name.data);
        promql_free((void *)selection->prefilters[i].value.data);
    }
    promql_free(selection->prefilters);
    promql_free(selection);
}
