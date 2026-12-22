// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef ML_KMEANS_H
#define ML_KMEANS_H

#include "ml_features.h"

#include <array>
#include <cstdint>
#include <ctime>
#include <limits>
#include <vector>

typedef struct web_buffer BUFFER;

struct ml_kmeans_inlined_t;

struct ml_kmeans_t {
    std::vector<DSample> cluster_centers;
    calculated_number_t min_dist;
    calculated_number_t max_dist;
    time_t after;
    time_t before;

    ml_kmeans_t() : min_dist(0), max_dist(0), after(0), before(0)
    {
    }

    explicit ml_kmeans_t(const ml_kmeans_inlined_t &inlined);
    ml_kmeans_t &operator=(const ml_kmeans_inlined_t &inlined);
};

// Converts Unix seconds read from ml.db or a child to the type kept in a model.
// Returns false when they do not fit: negative, past 2106, or not a valid time_t.
static inline bool ml_model_time_from_int64(int64_t t, uint32_t *model_time)
{
    if (t < 0 || t > (int64_t) std::numeric_limits<uint32_t>::max())
        return false;

    if constexpr (sizeof(time_t) < sizeof(int64_t)) {
        if (t > (int64_t) std::numeric_limits<time_t>::max())
            return false;
    }

    *model_time = (uint32_t) t;
    return true;
}

// For locally trained models, which cannot be refused.
static inline uint32_t ml_model_time_clamped(int64_t t)
{
    if (t < 0)
        return 0;

    if (t > (int64_t) std::numeric_limits<uint32_t>::max())
        return std::numeric_limits<uint32_t>::max();

    return (uint32_t) t;
}

// A trained model, as kept in memory: there are many per dimension, so its
// size dominates the memory of ML.
struct ml_kmeans_inlined_t {
    std::array<DSample, 2> cluster_centers;
    calculated_number_t min_dist;
    calculated_number_t max_dist;

    // Unix seconds, good until 2106. Unsigned: widen before subtracting.
    uint32_t after;
    uint32_t before;

    ml_kmeans_inlined_t() : min_dist(0), max_dist(0), after(0), before(0)
    {
    }

    explicit ml_kmeans_inlined_t(const ml_kmeans_t &km) : min_dist(km.min_dist), max_dist(km.max_dist),
        after(ml_model_time_clamped(km.after)), before(ml_model_time_clamped(km.before))
    {
        if (km.cluster_centers.size() == 2) {
            cluster_centers[0] = km.cluster_centers[0];
            cluster_centers[1] = km.cluster_centers[1];
        }
        else {
            cluster_centers[0].fill(0.0);
            cluster_centers[1].fill(0.0);
        }
    }

    ml_kmeans_inlined_t &operator=(const ml_kmeans_t &km)
    {
        if (km.cluster_centers.size() == 2) {
            cluster_centers[0] = km.cluster_centers[0];
            cluster_centers[1] = km.cluster_centers[1];
        }
        else {
            cluster_centers[0].fill(0.0);
            cluster_centers[1].fill(0.0);
        }
        min_dist = km.min_dist;
        max_dist = km.max_dist;
        after = ml_model_time_clamped(km.after);
        before = ml_model_time_clamped(km.before);
        return *this;
    }
};

static_assert(sizeof(ml_kmeans_inlined_t) == 120, "a larger model costs memory for every model of every dimension");

inline ml_kmeans_t::ml_kmeans_t(const ml_kmeans_inlined_t &inlined_km)
{
    cluster_centers.reserve(2);
    cluster_centers.push_back(inlined_km.cluster_centers[0]);
    cluster_centers.push_back(inlined_km.cluster_centers[1]);

    min_dist = inlined_km.min_dist;
    max_dist = inlined_km.max_dist;

    after = (time_t) inlined_km.after;
    before = (time_t) inlined_km.before;
}

inline ml_kmeans_t &ml_kmeans_t::operator=(const ml_kmeans_inlined_t &inlined_km)
{
    cluster_centers.clear();
    cluster_centers.reserve(2);
    cluster_centers.push_back(inlined_km.cluster_centers[0]);
    cluster_centers.push_back(inlined_km.cluster_centers[1]);

    min_dist = inlined_km.min_dist;
    max_dist = inlined_km.max_dist;

    after = (time_t) inlined_km.after;
    before = (time_t) inlined_km.before;
    return *this;
}

void ml_kmeans_init(ml_kmeans_t *kmeans);

void ml_kmeans_train(ml_kmeans_t *kmeans, const std::vector<DSample> &preprocessed_features, unsigned max_iters, time_t after, time_t before);

calculated_number_t ml_kmeans_anomaly_score(const ml_kmeans_inlined_t *kmeans, const DSample &DS);

void ml_kmeans_serialize(const ml_kmeans_inlined_t *inlined_km, BUFFER *wb);

bool ml_kmeans_deserialize(ml_kmeans_inlined_t *inlined_km, struct json_object *root);

#endif /* ML_KMEANS_H */
