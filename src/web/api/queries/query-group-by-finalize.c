// SPDX-License-Identifier: GPL-3.0-or-later

#include "query-internal.h"

// hgbc packs, per point, the count of hidden (percentage denominator)
// contributions and, in the top bit, whether any of them was itself partial
#define HGBC_PARTIAL_FLAG (1U << 31)
#define HGBC_COUNT_MASK   (~HGBC_PARTIAL_FLAG)

static bool group_by_pass_propagates_raw_contributor_counts(const QUERY_TARGET *qt, size_t pass) {
    // Raw count is an Agent-Cloud contract and needs an explicit capability before it can change.
    if(query_target_aggregatable(qt))
        return false;

    for(size_t p = 0; p <= pass; p++) {
        RRDR_GROUP_BY_FUNCTION aggregation = qt->request.group_by[p].aggregation;
        if(aggregation == RRDR_GROUP_BY_FUNCTION_AVERAGE ||
           aggregation == RRDR_GROUP_BY_FUNCTION_PERCENTAGE ||
           (qt->request.group_by[p].group_by & RRDR_GROUP_BY_PERCENTAGE_OF_INSTANCE))
            return false;
    }

    return true;
}

static bool group_by_pass_calculates_percentage(const QUERY_TARGET *qt, size_t pass) {
    return qt->request.group_by[pass].aggregation == RRDR_GROUP_BY_FUNCTION_PERCENTAGE ||
           (qt->request.group_by[pass].group_by & RRDR_GROUP_BY_PERCENTAGE_OF_INSTANCE);
}

static ALWAYS_INLINE void rrd2rrdr_group_by_add_metric_internal(
    RRDR *r_dst, size_t d_dst, RRDR *r_tmp, size_t d_tmp,
    RRDR_GROUP_BY_FUNCTION group_by_aggregate_function,
    STORAGE_POINT *query_points, bool propagate_raw_contributor_counts,
    bool track_raw_anomaly_contributors, const uint32_t *source_anomaly_contributors) {
    if(!r_tmp || r_dst == r_tmp || !(r_tmp->od[d_tmp] & RRDR_DIMENSION_QUERIED))
        return;

    internal_fatal(r_dst->n != r_tmp->n, "QUERY: group-by source and destination do not have the same number of rows");
    internal_fatal(d_dst >= r_dst->d, "QUERY: group-by destination dimension number exceeds destination RRDR size");
    internal_fatal(d_tmp >= r_tmp->d, "QUERY: group-by source dimension number exceeds source RRDR size");
    internal_fatal(!r_dst->dqp, "QUERY: group-by destination is not properly prepared (missing dqp array)");
    internal_fatal(!r_dst->gbc, "QUERY: group-by destination is not properly prepared (missing gbc array)");

    bool hidden_dimension_on_percentage_of_group = (r_tmp->od[d_tmp] & RRDR_DIMENSION_HIDDEN) && r_dst->vh;

    if(!hidden_dimension_on_percentage_of_group) {
        r_dst->od[d_dst] |= r_tmp->od[d_tmp];
        storage_point_merge_to(r_dst->dqp[d_dst], *query_points);
    }

    // do the group_by
    for(size_t i = 0; i != rrdr_rows(r_tmp) ; i++) {

        size_t idx_tmp = i * r_tmp->d + d_tmp;
        NETDATA_DOUBLE n_tmp = r_tmp->v[ idx_tmp ];
        RRDR_VALUE_FLAGS o_tmp = r_tmp->o[ idx_tmp ];
        NETDATA_DOUBLE ar_tmp = r_tmp->ar[ idx_tmp ];

        if(o_tmp & RRDR_VALUE_EMPTY)
            continue;

        size_t idx_dst = i * r_dst->d + d_dst;
        NETDATA_DOUBLE *cn = (hidden_dimension_on_percentage_of_group) ? &r_dst->vh[ idx_dst ] : &r_dst->v[ idx_dst ];
        RRDR_VALUE_FLAGS *co = &r_dst->o[ idx_dst ];
        NETDATA_DOUBLE *ar = &r_dst->ar[ idx_dst ];
        uint32_t *gbc = &r_dst->gbc[ idx_dst ];

        switch(group_by_aggregate_function) {
            default:
            case RRDR_GROUP_BY_FUNCTION_AVERAGE:
            case RRDR_GROUP_BY_FUNCTION_SUM:
            case RRDR_GROUP_BY_FUNCTION_PERCENTAGE:
                if(isnan(*cn))
                    *cn = n_tmp;
                else
                    *cn += n_tmp;
                break;

            case RRDR_GROUP_BY_FUNCTION_MIN:
                if(isnan(*cn) || n_tmp < *cn)
                    *cn = n_tmp;
                break;

            case RRDR_GROUP_BY_FUNCTION_MAX:
                if(isnan(*cn) || n_tmp > *cn)
                    *cn = n_tmp;
                break;

            case RRDR_GROUP_BY_FUNCTION_EXTREMES:
                // For extremes, we need to keep track of the value with the maximum absolute value
                if(isnan(*cn) || fabsndd(n_tmp) > fabsndd(*cn))
                    *cn = n_tmp;
                break;
        }

        if(!hidden_dimension_on_percentage_of_group) {
            *co &= ~RRDR_VALUE_EMPTY;
            *co |= (o_tmp & (RRDR_VALUE_RESET | RRDR_VALUE_PARTIAL));
            *ar += ar_tmp;
            *gbc += propagate_raw_contributor_counts ? r_tmp->gbc[idx_tmp] : 1;
            if(track_raw_anomaly_contributors)
                r_dst->arc[idx_dst] += source_anomaly_contributors[idx_tmp];
        }
        else if(r_dst->hgbc) {
            // count the hidden (denominator) contributions too, so that
            // an incomplete denominator can be detected as partial; a
            // denominator source that is itself partial (a shadow bucket
            // stamped at its own pass) taints the point through the top
            // bit - hgbc is internal to group-by and never leaves finalize
            r_dst->hgbc[idx_dst]++;
            if(o_tmp & RRDR_VALUE_PARTIAL)
                r_dst->hgbc[idx_dst] |= HGBC_PARTIAL_FLAG;
        }
    }
}

void rrd2rrdr_group_by_add_metric(RRDR *r_dst, size_t d_dst, RRDR *r_tmp, size_t d_tmp,
                                  RRDR_GROUP_BY_FUNCTION group_by_aggregate_function,
                                  STORAGE_POINT *query_points, size_t pass __maybe_unused) {
    rrd2rrdr_group_by_add_metric_internal(
        r_dst, d_dst, r_tmp, d_tmp, group_by_aggregate_function, query_points, false, false, NULL);
}

NEVER_INLINE
static void rrd2rrdr_group_by_add_metric_with_raw_contributor_counts(
    RRDR *r_dst, size_t d_dst, RRDR *r_tmp, size_t d_tmp,
    RRDR_GROUP_BY_FUNCTION group_by_aggregate_function, STORAGE_POINT *query_points) {
    rrd2rrdr_group_by_add_metric_internal(
        r_dst, d_dst, r_tmp, d_tmp, group_by_aggregate_function, query_points, true, false, NULL);
}

NEVER_INLINE
static void rrd2rrdr_group_by_add_metric_with_raw_anomaly_contributors(
    RRDR *r_dst, size_t d_dst, RRDR *r_tmp, size_t d_tmp,
    RRDR_GROUP_BY_FUNCTION group_by_aggregate_function, STORAGE_POINT *query_points) {
    rrd2rrdr_group_by_add_metric_internal(
        r_dst, d_dst, r_tmp, d_tmp, group_by_aggregate_function, query_points,
        false, true, r_tmp->gbc);
}

struct group_by_contributor_start {
    size_t row;
    uint32_t dimension;
    bool hidden;
};

struct group_by_expectations {
    uint32_t *gbc;
    uint32_t *hgbc;
    struct group_by_contributor_start *starts;
    size_t starts_used;
};

static void group_by_expectation_add(struct group_by_expectations *expected,
                                     uint32_t dimension, bool hidden) {
    uint32_t *counts = hidden ? expected->hgbc : expected->gbc;
    if(counts)
        counts[dimension]++;
}

static size_t group_by_metric_first_row(const RRDR *r, const QUERY_METRIC *qm) {
    time_t first = 0;
    for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
        time_t tier_first = qm->tiers[tier].db_first_time_s;
        if(tier_first && (!first || tier_first < first))
            first = tier_first;
    }

    if(!r->n || !first || first <= r->t[0])
        return 0;

    // Rows are stamped at the end of their bucket. Include the bucket that
    // contains the first sample, even for coarser views.
    return 1 + (size_t)((first - r->t[0] - 1) / r->view.update_every);
}

static struct group_by_expectations group_by_expectations_create(RRDR *r) {
    ONEWAYALLOC *owa = r->internal.owa;
    if(r->group_by.r || (r->internal.qt->request.cardinality_limit &&
                         r->d > r->internal.qt->request.cardinality_limit)) {
        r->first_expected_row = onewayalloc_callocz(owa, r->d, sizeof(*r->first_expected_row));
        for(size_t d = 0; d < r->d; d++)
            r->first_expected_row[d] = r->n;
    }

    return (struct group_by_expectations) {
        .gbc = onewayalloc_callocz(owa, r->d, sizeof(uint32_t)),
        .hgbc = r->hgbc ? onewayalloc_callocz(owa, r->d, sizeof(uint32_t)) : NULL,
    };
}

static void group_by_expect_contributor(RRDR *r, struct group_by_expectations *expected,
                                        uint32_t dimension, size_t row, bool hidden) {
    if(row >= r->n)
        return;

    if(r->first_expected_row && !hidden)
        r->first_expected_row[dimension] = MIN(r->first_expected_row[dimension], row);

    if(!row) {
        group_by_expectation_add(expected, dimension, hidden);
        return;
    }

    if(!expected->starts)
        expected->starts = onewayalloc_callocz(r->internal.owa, r->internal.qt->query.used,
                                               sizeof(*expected->starts));
    expected->starts[expected->starts_used++] = (struct group_by_contributor_start) {
        .row = row,
        .dimension = dimension,
        .hidden = hidden,
    };
}

static int group_by_compare_contributor_starts(const void *a, const void *b) {
    size_t row_a = ((const struct group_by_contributor_start *)a)->row;
    size_t row_b = ((const struct group_by_contributor_start *)b)->row;
    return (row_a > row_b) - (row_a < row_b);
}

// At each pass, distinguish an expected contributor with no value from a
// source that had yet to start. Propagate partial flags through nonempty
// groups and count an empty group if it was expected to contribute.
static void rrd2rrdr_group_by_stamp_partial(RRDR *r, struct group_by_expectations *expected) {
    if(expected->starts_used > 1)
        qsort(expected->starts, expected->starts_used, sizeof(*expected->starts),
              group_by_compare_contributor_starts);

    QUERY_TARGET *qt = r->internal.qt;
    time_t trim_after = r->partial_data_trimming.expected_after;
    bool trim = r->n && !r->group_by.r && !query_target_aggregatable(qt) &&
                r->t[0] < trim_after && trim_after < qt->window.before;
    size_t previous_missing = 0;
    size_t next_start = 0;
    for(size_t row = 0; row < r->n; row++) {
        while(next_start < expected->starts_used && expected->starts[next_start].row == row) {
            const struct group_by_contributor_start *start = &expected->starts[next_start++];
            group_by_expectation_add(expected, start->dimension, start->hidden);
        }

        // The previous row supplies the baseline for the live-edge trim.
        bool check_trim = trim && (r->t[row] >= trim_after ||
                                  (row + 1 < r->n && r->t[row + 1] >= trim_after));
        size_t actual = 0, missing = 0;
        for(size_t d = 0; d < r->d; d++) {
            size_t idx = row * r->d + d;
            uint32_t gbc = r->gbc[idx];
            uint32_t hgbc = r->hgbc ? r->hgbc[idx] : 0;
            uint32_t wanted = expected->gbc[d];
            uint32_t wanted_hidden = expected->hgbc ? expected->hgbc[d] : 0;
            uint32_t missing_hidden = wanted_hidden - MIN(wanted_hidden, hgbc & HGBC_COUNT_MASK);
            if(check_trim && (r->od[d] & RRDR_DIMENSION_QUERIED)) {
                actual += gbc;
                missing += wanted - MIN(wanted, gbc);
                missing += missing_hidden;
            }

            if(gbc && (gbc < wanted || missing_hidden || (hgbc & HGBC_PARTIAL_FLAG)))
                r->o[idx] |= RRDR_VALUE_PARTIAL;
        }

        if(check_trim) {
            if(r->t[row] >= trim_after && (missing > previous_missing || (!actual && missing))) {
                r->partial_data_trimming.trimmed_after = r->t[row];
                r->rows = row;
                break;
            }
            previous_missing = missing;
        }
    }

    onewayalloc_freez(r->internal.owa, expected->gbc);
    onewayalloc_freez(r->internal.owa, expected->hgbc);
    onewayalloc_freez(r->internal.owa, expected->starts);
}

void rrdr2rrdr_group_by_calculate_percentage_of_group(RRDR *r) {
    if(!r->vh)
        return;

    if(query_target_aggregatable(r->internal.qt) && query_has_group_by_aggregation_percentage(r->internal.qt))
        return;

    for(size_t i = 0; i < r->n ;i++) {
        NETDATA_DOUBLE *cn = &r->v[ i * r->d ];
        NETDATA_DOUBLE *ch = &r->vh[ i * r->d ];

        for(size_t d = 0; d < r->d ;d++) {
            NETDATA_DOUBLE n = cn[d];
            NETDATA_DOUBLE h = ch[d];

            if(isnan(n))
                cn[d] = 0.0;

            else if(isnan(h))
                cn[d] = 100.0;

            else {
                // all series collected zeros (or cancel out): report 0%, not a gap
                NETDATA_DOUBLE t = n + h;
                cn[d] = (t != 0.0) ? (n * 100.0 / t) : 0.0;
            }
        }
    }
}


void rrd2rrdr_convert_values_to_percentage_of_total(RRDR *r) {
    if(!(r->internal.qt->window.options & RRDR_OPTION_PERCENTAGE) || query_target_aggregatable(r->internal.qt))
        return;

    size_t global_min_max_values = 0;
    NETDATA_DOUBLE global_min = NAN, global_max = NAN;

    for(size_t i = 0; i != r->n ;i++) {
        NETDATA_DOUBLE *cn = &r->v[ i * r->d ];
        RRDR_VALUE_FLAGS *co = &r->o[ i * r->d ];

        NETDATA_DOUBLE total = 0;
        for (size_t d = 0; d < r->d; d++) {
            if (unlikely(!(r->od[d] & RRDR_DIMENSION_QUERIED)))
                continue;

            if(co[d] & RRDR_VALUE_EMPTY)
                continue;

            total += cn[d];
        }

        if(total == 0.0)
            total = 1.0;

        for (size_t d = 0; d < r->d; d++) {
            if (unlikely(!(r->od[d] & RRDR_DIMENSION_QUERIED)))
                continue;

            if(co[d] & RRDR_VALUE_EMPTY)
                continue;

            NETDATA_DOUBLE n = cn[d];
            n = cn[d] = n * 100.0 / total;

            if(unlikely(!global_min_max_values++))
                global_min = global_max = n;
            else {
                if(n < global_min)
                    global_min = n;
                if(n > global_max)
                    global_max = n;
            }
        }
    }

    r->view.min = global_min;
    r->view.max = global_max;

    if(!r->dview)
        // v1 query
        return;

    // v2 query

    for (size_t d = 0; d < r->d; d++) {
        if (unlikely(!(r->od[d] & RRDR_DIMENSION_QUERIED)))
            continue;

        size_t count = 0;
        NETDATA_DOUBLE min = 0.0, max = 0.0, sum = 0.0, ars = 0.0;
        for(size_t i = 0; i != r->rows ;i++) { // we use r->rows to respect trimming
            size_t idx = i * r->d + d;

            RRDR_VALUE_FLAGS o = r->o[ idx ];

            if (o & RRDR_VALUE_EMPTY)
                continue;

            NETDATA_DOUBLE ar = r->ar[ idx ];
            ars += ar;

            NETDATA_DOUBLE n = r->v[ idx ];
            sum += n;

            if(!count++)
                min = max = n;
            else {
                if(n < min)
                    min = n;
                if(n > max)
                    max = n;
            }
        }

        r->dview[d] = (STORAGE_POINT) {
            .sum = sum,
            .count = count,
            .min = min,
            .max = max,
            .anomaly_count = (size_t)(ars * RRDR_DVIEW_ANOMALY_COUNT_MULTIPLIER / 100.0),
        };
    }
}

RRDR *rrd2rrdr_group_by_finalize(RRDR *r_tmp) {
    QUERY_TARGET *qt = r_tmp->internal.qt;

    if(!r_tmp->group_by.r) {
        // v1 query
        rrd2rrdr_convert_values_to_percentage_of_total(r_tmp);
        return r_tmp;
    }
    // v2 query

    // The first pass receives actual contributions during query execution.
    RRDR *last_r = r_tmp->group_by.r;
    struct group_by_expectations expected = group_by_expectations_create(last_r);
    for(size_t m = 0; m < qt->query.used; m++) {
        QUERY_METRIC *qm = query_metric(qt, m);
        group_by_expect_contributor(last_r, &expected, qm->grouped_as.first_slot,
                                    group_by_metric_first_row(last_r, qm),
                                    (qm->status & RRDR_DIMENSION_HIDDEN) && last_r->vh);
    }
    rrd2rrdr_group_by_stamp_partial(last_r, &expected);

    if(group_by_pass_calculates_percentage(qt, 0))
        rrdr2rrdr_group_by_calculate_percentage_of_group(last_r);

    RRDR *r = last_r->group_by.r;
    if(r) {
        const size_t pass = 1;
        bool propagate_raw_contributor_counts = group_by_pass_propagates_raw_contributor_counts(qt, pass);
        expected = group_by_expectations_create(r);

        if(propagate_raw_contributor_counts) {
            // This pass counts metrics, using the first pass's mapping to the
            // final group. Other aggregations count one per prior group.
            for(size_t m = 0; m < qt->query.used; m++) {
                QUERY_METRIC *qm = query_metric(qt, m);
                group_by_expect_contributor(r, &expected, last_r->dgbs[qm->grouped_as.first_slot],
                                            group_by_metric_first_row(r, qm), false);
            }
        }

        for(size_t d = 0; d < last_r->d; d++) {
            if(!propagate_raw_contributor_counts)
                group_by_expect_contributor(r, &expected, last_r->dgbs[d], last_r->first_expected_row[d],
                                            (last_r->od[d] & RRDR_DIMENSION_HIDDEN) && r->vh);

            if(r->arc)
                rrd2rrdr_group_by_add_metric_with_raw_anomaly_contributors(
                    r, last_r->dgbs[d], last_r, d,
                    qt->request.group_by[pass].aggregation, &last_r->dqp[d]);
            else if(propagate_raw_contributor_counts)
                rrd2rrdr_group_by_add_metric_with_raw_contributor_counts(
                    r, last_r->dgbs[d], last_r, d,
                    qt->request.group_by[pass].aggregation, &last_r->dqp[d]);
            else
                rrd2rrdr_group_by_add_metric(
                    r, last_r->dgbs[d], last_r, d,
                    qt->request.group_by[pass].aggregation, &last_r->dqp[d], pass);
        }
        rrd2rrdr_group_by_stamp_partial(r, &expected);
        if(group_by_pass_calculates_percentage(qt, pass))
            rrdr2rrdr_group_by_calculate_percentage_of_group(r);

        last_r = r;
    }

    ONEWAYALLOC *owa = last_r->internal.owa;
    // the hidden contribution counters are internal to the group-by passes
    onewayalloc_freez(owa, last_r->hgbc);
    last_r->hgbc = NULL;

    // execution flags a cancellation on the first grouped RRDR; keep it on the one returned
    RRDR_RESULT_FLAGS cancel_flags = 0;
    for(r = r_tmp; r; r = r->group_by.r)
        cancel_flags |= r->view.flags & (RRDR_RESULT_FLAG_CANCEL | RRDR_RESULT_FLAG_TIMEOUT);
    last_r->view.flags |= cancel_flags;

    // free all RRDRs except the last one
    r = r_tmp;
    while(r != last_r) {
        r_tmp = r->group_by.r;
        r->group_by.r = NULL;
        rrdr_free(r->internal.owa, r);
        r = r_tmp;
    }
    r = last_r;

    // find the final aggregation
    RRDR_GROUP_BY_FUNCTION aggregation = qt->request.group_by[0].aggregation;
    size_t final_pass = 0;
    for(size_t g = 0; g < MAX_QUERY_GROUP_BY_PASSES ;g++)
        if(qt->request.group_by[g].group_by != RRDR_GROUP_BY_NONE) {
            aggregation = qt->request.group_by[g].aggregation;
            final_pass = g;
        }

    bool final_percentage = group_by_pass_calculates_percentage(qt, final_pass);
    uint32_t *anomaly_contributor_counts =
        (aggregation == RRDR_GROUP_BY_FUNCTION_AVERAGE || final_percentage) && r->arc ? r->arc : r->gbc;

    // for every aggregation except AVERAGE the plotted value is already the
    // final group aggregate (the percentage, the sum, the min, the max), so
    // the sts pair must average over the view rows to stay consistent with
    // min/max (row extremes), not over the per-point source contributions
    // (gbc); AVERAGE accumulates pre-division group sums, so its (sum, gbc)
    // pair is a correct weighted mean; in aggregatable (raw) mode the cloud
    // derives the statistics, so the (sum, gbc) pair is kept as-is
    bool stats_by_rows =
        aggregation != RRDR_GROUP_BY_FUNCTION_AVERAGE && !query_target_aggregatable(qt);

    // apply averaging, remove RRDR_VALUE_EMPTY, find the non-zero dimensions, min and max
    size_t global_min_max_values = 0;
    size_t dimensions_nonzero = 0;
    NETDATA_DOUBLE global_min = NAN, global_max = NAN;
    for (size_t d = 0; d < r->d; d++) {
        if (unlikely(!(r->od[d] & RRDR_DIMENSION_QUERIED)))
            continue;

        size_t points_nonzero = 0;
        NETDATA_DOUBLE min = 0, max = 0, sum = 0, ars = 0;
        size_t count = 0;

        for(size_t i = 0; i != r->n ;i++) {
            size_t idx = i * r->d + d;

            NETDATA_DOUBLE *cn = &r->v[ idx ];
            RRDR_VALUE_FLAGS *co = &r->o[ idx ];
            NETDATA_DOUBLE *ar = &r->ar[ idx ];
            uint32_t gbc = r->gbc[ idx ];
            // Keep this load here to preserve the optimized hot-path code shape.
            // cppcheck-suppress variableScope
            uint32_t anomaly_contributors = anomaly_contributor_counts[idx];

            if(likely(gbc)) {
                *co &= ~RRDR_VALUE_EMPTY;

                NETDATA_DOUBLE n;

                sum += *cn;

                // when the sts pair is per-row, the anomaly rate must also be
                // accumulated per-row (the row mean), not per-contribution
                ars += stats_by_rows ? (*ar / (NETDATA_DOUBLE)anomaly_contributors) : *ar;

                if(aggregation == RRDR_GROUP_BY_FUNCTION_AVERAGE && !query_target_aggregatable(qt))
                    n = (*cn /= gbc);
                else
                    n = *cn;

                if(!query_target_aggregatable(qt))
                    *ar /= anomaly_contributors;

                if(islessgreater(n, 0.0))
                    points_nonzero++;

                if(unlikely(!count))
                    min = max = n;
                else {
                    if(n < min)
                        min = n;

                    if(n > max)
                        max = n;
                }

                if(unlikely(!global_min_max_values++))
                    global_min = global_max = n;
                else {
                    if(n < global_min)
                        global_min = n;

                    if(n > global_max)
                        global_max = n;
                }

                count += stats_by_rows ? 1 : gbc;
            }
        }

        if(points_nonzero) {
            r->od[d] |= RRDR_DIMENSION_NONZERO;
            dimensions_nonzero++;
        }

        r->dview[d] = (STORAGE_POINT) {
            .sum = sum,
            .count = count,
            .min = min,
            .max = max,
            .anomaly_count = (size_t)(ars * RRDR_DVIEW_ANOMALY_COUNT_MULTIPLIER / 100.0),
        };
    }

    // Anomaly contributor counts are only needed while finalizing group-by.
    onewayalloc_freez(owa, r->arc);
    r->arc = NULL;

    r->view.min = global_min;
    r->view.max = global_max;

    if(!dimensions_nonzero && (qt->window.options & RRDR_OPTION_NONZERO)) {
        // all dimensions are zero
        // remove the nonzero option
        qt->window.options &= ~RRDR_OPTION_NONZERO;
    }

    rrd2rrdr_convert_values_to_percentage_of_total(r);

    // update query instance counts in query host and query context
    {
        size_t h = 0, c = 0, i = 0;
        for(; h < qt->nodes.used ; h++) {
            QUERY_NODE *qn = &qt->nodes.array[h];

            for(; c < qt->contexts.used ;c++) {
                QUERY_CONTEXT *qc = &qt->contexts.array[c];

                if(!rrdcontext_acquired_belongs_to_host(qc->rca, qn->rrdhost))
                    break;

                for(; i < qt->instances.used ;i++) {
                    QUERY_INSTANCE *qi = &qt->instances.array[i];

                    if(!rrdinstance_acquired_belongs_to_context(qi->ria, qc->rca))
                        break;

                    if(qi->metrics.queried) {
                        qc->instances.queried++;
                        qn->instances.queried++;
                    }
                    else if(qi->metrics.failed) {
                        qc->instances.failed++;
                        qn->instances.failed++;
                    }
                }
            }
        }
    }

    return r;
}
