#ifndef ML_LOOKUP_H
#define ML_LOOKUP_H

#include "ml_enums.h"
#include "ml_kmeans.h"
#include "ml_chart.h"


// Upper bound on the prediction history ring:
//   diff_n (0..1) + smoothing window (1..5) + lag_n (1..5)
// per the clamps in ml_config_load(). ml_dimension_predict() asserts the
// effective n against this.
#define ML_DIMENSION_MAX_CNS 11

// ML's record of a dimension. The RRDDIM owns one reference and every queued request another, so the record can outlive
// the dimension: ml_dimension_delete() detaches it, setting rd to NULL under slock, before anything of the RRDDIM is
// torn down. So:
//
//   - the collector and whoever else holds the RRDDIM use the record through rd->ml_dimension, with no reference
//   - under slock, an attached record has a valid rd; its chart may still be gone, so rd->rrdset MUST NOT be used
//   - to use the RRDDIM without slock, or its chart or node, acquire them with AcquiredDimension
//
// Lock order: rrd_rdlock(), chart->mls_spinlock, slock, the tier spinlocks. The delete callbacks take the record locks,
// possibly under a dictionary lock, so no dictionary lock can be taken while holding one.
struct ml_dimension_t {
    RRDDIM *rd;
    RRDDIM_ACQUIRED *rda;   // the item of rd in the dimensions index, not acquired; valid while rd is set
    ml_chart_t *chart;      // referenced, never NULL in a record of an RRDDIM
    uint32_t refcount;

    enum ml_metric_type mt;
    enum ml_training_status ts;
    enum ml_machine_learning_status mls;
    SPINLOCK slock;
    uint32_t suppression_window_counter;
    uint32_t suppression_anomaly_counter;
    uint32_t reset_generation;
    bool training_in_progress;
    bool has_received_downstream_model;
    bool create_new_model_queued;

    // Prediction history, an inline ring instead of a heap vector: at most 11
    // doubles, so a vector cost 24 bytes of header plus a 128-byte allocation
    // to hold 88 bytes of payload.
    //
    // cns_count is the LOGICAL size and carries the warmup progress that
    // cns.size() used to carry. Every site that used to cns.clear() MUST zero
    // both cns_count and cns_head; zeroing cns_head alone would leave stale
    // history readable.
    uint8_t cns_head;
    uint8_t cns_count;

    std::vector<ml_kmeans_inlined_t> km_contexts;

    calculated_number_t cns[ML_DIMENSION_MAX_CNS];
};

ml_dimension_t *ml_dimension_ref(ml_dimension_t *dim);
void ml_dimension_unref(ml_dimension_t *dim);

bool
ml_dimension_predict(ml_dimension_t *dim, calculated_number_t value, bool exists);

// host is the RRDHOST the streaming connection that delivered this payload is authenticated for.
// The payload's machine-guid must name that same host; see the implementation.
bool ml_dimension_deserialize_kmeans(RRDHOST *host, const char *json_str);

// Set dim's post-training state (mt/ts/suppression counters). Caller must hold
// dim->slock. Used by both the successful-training path and the undersampled
// early-return so the post-cycle state machine stays in sync.
void ml_dimension_finalize_constant_state(ml_dimension_t *dim);

// Holds the dimension of a record, its chart and its node for as long as it lives. The caller MUST hold a reference to
// the record. The node needs a pin: the reference of its index item does not keep the RRDHOST allocated (see
// metadata_lifetime_lock in rrdhost.h). The pin MUST be released on the thread that took it, so an object MUST be
// destroyed on the thread that created it.
class AcquiredDimension {
public:
    explicit AcquiredDimension(ml_dimension_t *dim);
    ~AcquiredDimension();

    // the destructor releases what was acquired, so the object can be neither copied nor moved
    AcquiredDimension(const AcquiredDimension &) = delete;
    AcquiredDimension &operator=(const AcquiredDimension &) = delete;

    AcquiredDimension(AcquiredDimension &&) = delete;
    AcquiredDimension &operator=(AcquiredDimension &&) = delete;

    bool acquired() const {
        return AcqRD != nullptr;
    }

    const char *acquire_failure() const {
        return acquire_failure_reason;
    }

    // not acquired, but the dimension still exists and can come back (a child reconnects, a chart is revived, a node
    // removal gives up)
    bool unavailable_temporarily() const {
        return temporarily_unavailable;
    }

private:
    const char *acquire_failure_reason = "ok";
    bool temporarily_unavailable = false;
    RRDHOST *PinnedRH = nullptr;
    RRDSET_ACQUIRED *AcqRS = nullptr;
    RRDDIM_ACQUIRED *AcqRD = nullptr;
};

#endif /* ML_LOOKUP_H */
