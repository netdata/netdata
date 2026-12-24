// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_RRDLABELS_H
#define NETDATA_RRDLABELS_H

#include "libnetdata/libnetdata.h"

typedef enum __attribute__ ((__packed__)) rrdlabel_source {
    RRDLABEL_SRC_AUTO       = (1 << 0), // set when Netdata found the label by some automation
    RRDLABEL_SRC_CONFIG     = (1 << 1), // set when the user configured the label
    RRDLABEL_SRC_K8S        = (1 << 2), // set when this label is found from k8s (RRDLABEL_SRC_AUTO should also be set)
    RRDLABEL_SRC_ACLK       = (1 << 3), // set when this label is found from ACLK (RRDLABEL_SRC_AUTO should also be set)

    // more sources can be added here

    RRDLABEL_FLAG_DONT_DELETE   = (1 << 29), // set when this label should never be removed (can be overwritten though)
    RRDLABEL_FLAG_OLD           = (1 << 30), // marks for rrdlabels internal use - they are not exposed outside rrdlabels
    RRDLABEL_FLAG_NEW           = (1U << 31) // marks for rrdlabels internal use - they are not exposed outside rrdlabels
} RRDLABEL_SRC;

#define RRDLABEL_FLAG_INTERNAL (RRDLABEL_FLAG_OLD | RRDLABEL_FLAG_NEW | RRDLABEL_FLAG_DONT_DELETE)

#define RRDLABELS_MAX_NAME_LENGTH 200
#define RRDLABELS_MAX_VALUE_LENGTH 800 // 800 in bytes, up to 200 UTF-8 characters

struct rrdlabels;
typedef struct rrdlabels RRDLABELS;

void rrdlabels_aral_init(bool with_stats);
void rrdlabels_aral_destroy(bool with_stats);
RRDLABELS *rrdlabels_create(void);
void rrdlabels_destroy(RRDLABELS *labels_dict);
void rrdlabels_flush(RRDLABELS *labels);
void rrdlabels_add(RRDLABELS *labels, const char *name, const char *value, RRDLABEL_SRC ls);
// like rrdlabels_add() but returns true when the call actually changed the
// label set (new key, or value changed for an existing key); false when the
// key already existed with the same value.
bool rrdlabels_add_changed(RRDLABELS *labels, const char *name, const char *value, RRDLABEL_SRC ls);
void rrdlabels_add_pair(RRDLABELS *labels, const char *string, RRDLABEL_SRC ls);
void rrdlabels_value_to_buffer_array_item_or_null(RRDLABELS *labels, BUFFER *wb, const char *key);
void rrdlabels_key_to_buffer_array_item(RRDLABELS *labels, BUFFER *wb);
void rrdlabels_key_to_buffer_array_or_string_or_null(RRDLABELS *labels, BUFFER *wb);
void rrdlabels_get_value_strdup_or_null(RRDLABELS *labels, char **value, const char *key);
void rrdlabels_get_value_to_buffer_or_unset(RRDLABELS *labels, BUFFER *wb, const char *key, const char *unset);
bool rrdlabels_exist(RRDLABELS *labels, const char *key);
size_t rrdlabels_entries(RRDLABELS *labels __maybe_unused);
uint32_t rrdlabels_version(RRDLABELS *labels __maybe_unused);
void rrdlabels_get_value_strcpyz(RRDLABELS *labels, char *dst, size_t dst_len, const char *key);

void rrdlabels_unmark_all(RRDLABELS *labels);
void rrdlabels_remove_all_unmarked(RRDLABELS *labels);

// OR RRDLABEL_FLAG_OLD onto every entry whose source bits intersect src_match.
// Used after a best-effort loader (e.g. the kubernetes labels script) fails,
// so labels from that source survive the next rrdlabels_remove_all_unmarked()
// prune even though the loader did not re-add them this round.
void rrdlabels_mark_source_as_old(RRDLABELS *labels, RRDLABEL_SRC src_match);

int rrdlabels_walkthrough_read(RRDLABELS *labels, int (*callback)(const char *name, const char *value, RRDLABEL_SRC ls, void *data), void *data);
int rrdlabels_walkthrough_read_string(RRDLABELS *labels, int (*callback)(STRING *name, STRING *value, RRDLABEL_SRC ls, void *data), void *data);

// Takes references on the names and the values of all labels, in one lock hold, and returns the number of labels.
// `pairs` has room for `capacity` labels, 2 * capacity pointers: name, value, name, value, ... It is not used when the
// capacity is 0. When the result is not larger than `capacity`, the caller owns one reference on each string of that
// many labels (string_freez()). Otherwise nothing is written and nothing is taken: ask again with more room.
size_t rrdlabels_pairs_dup(RRDLABELS *labels, STRING **pairs, size_t capacity);

// The value of the label whose name has these bytes, or NULL without one. The caller owns one reference (string_freez()).
STRING *rrdlabels_value_dup(RRDLABELS *labels, const char *name, size_t length);

void rrdlabels_log_to_buffer(RRDLABELS *labels, BUFFER *wb);
bool rrdlabels_match_simple_pattern(RRDLABELS *labels, const char *simple_pattern_txt);

SIMPLE_PATTERN_RESULT rrdlabels_match_simple_pattern_parsed(RRDLABELS *labels, SIMPLE_PATTERN *pattern, char equal, size_t *searches);

// Forward declaration for RRDLABELS_AGGREGATED
struct rrdlabels_aggregated;
// Full text search through labels - matches if either key OR value matches the pattern
// If agg is NULL and matches are found, a new aggregated structure is created and returned
// If agg is not NULL, matches are added to it and it is returned
// Returns NULL only if no matches found and agg was NULL
struct rrdlabels_aggregated *rrdlabels_full_text_search(RRDLABELS *labels, SIMPLE_PATTERN *pattern, struct rrdlabels_aggregated *agg, size_t *searches);
int rrdlabels_to_buffer(RRDLABELS *labels, BUFFER *wb, const char *before_each, const char *equal, const char *quote, const char *between_them,
                        bool (*filter_callback)(const char *name, const char *value, RRDLABEL_SRC ls, void *data), void *filter_data,
                        void (*name_sanitizer)(char *dst, const char *src, size_t dst_size),
                        void (*value_sanitizer)(char *dst, const char *src, size_t dst_size));
void rrdlabels_to_buffer_json_members(RRDLABELS *labels, BUFFER *wb);

// migrate dst toward src by key/value: labels present in src but missing from
// dst are added, labels present in dst but missing from src are removed
// (entries flagged RRDLABEL_FLAG_DONT_DELETE are preserved). The RRDLABEL_SRC
// bits on entries that are already present in both are NOT reconciled to src.
// Returns true when at least one label was added or removed, false otherwise.
// A false return does not imply dst equals src bit-for-bit (preserved
// DONT_DELETE entries and unchanged RRDLABEL_SRC bits can still differ).
bool rrdlabels_migrate_to_these(RRDLABELS *dst, RRDLABELS *src);

// Atomically reconcile keys selected by owns, ignoring other source keys and preserving other
// destination labels. Selected DONT_DELETE entries survive when absent from src.
// Source changes count as changes; the destination version is monotonic.
bool rrdlabels_replace_subset(RRDLABELS *dst, RRDLABELS *src,
                              bool (*owns)(const char *name, RRDLABEL_SRC source, void *data), void *data);

// finalize a CLABEL stream commit: remove unmarked entries and report whether
// the resulting label set differs from the pre-commit set (added, removed, or
// value-changed entries).
bool rrdlabels_remove_all_unmarked_and_changed(RRDLABELS *labels);
void rrdlabels_copy(RRDLABELS *dst, RRDLABELS *src);
void rrdlabels_replace(RRDLABELS *dst, RRDLABELS *src);
size_t rrdlabels_common_count(RRDLABELS *labels1, RRDLABELS *labels2);

int rrdlabels_unittest(void);
size_t rrdlabels_sanitize_name(char *dst, const char *src, size_t dst_size);

// unfortunately this break when defined in exporting_engine.h
bool exporting_labels_filter_callback(const char *name, const char *value, RRDLABEL_SRC ls, void *data);

int rrdlabels_registry_count(void);

#endif /* NETDATA_RRDLABELS_H */
