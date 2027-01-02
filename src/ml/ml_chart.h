// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_ML_CHART_H
#define NETDATA_ML_CHART_H

#include "ml_host.h"

struct ml_dimension_t;

// ML's record of a chart. The RRDSET owns one reference and every dimension record of the chart another, so the record
// can outlive the chart: ml_chart_delete() detaches it, setting rs to NULL under mls_spinlock. While it is attached
// under mls_spinlock, the RRDSET is allocated. Its node may not be, when somebody holds the chart without a pin on the
// node, so rs->rrdhost MUST NOT be used without a pin: machine_guid finds the node.
struct ml_chart_t {
    RRDSET *rs;
    STRING *machine_guid;
    uint32_t refcount;
    ml_machine_learning_stats_t mls;
    SPINLOCK mls_spinlock;
};

ml_chart_t *ml_chart_ref(ml_chart_t *chart);
void ml_chart_unref(ml_chart_t *chart);

void ml_chart_reset_stats(ml_chart_t *chart);
ml_machine_learning_stats_t ml_chart_get_stats(ml_chart_t *chart);
void ml_chart_update_dimension(ml_chart_t *chart, ml_dimension_t *dim, bool is_anomalous);

#endif /* NETDATA_ML_CHART_H */
