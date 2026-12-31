// SPDX-License-Identifier: GPL-3.0-or-later

#include "ml_config.h"
#include "ml_dimension.h"
#include "ml_features.h"
#include "ml_kmeans.h"
#include "ml_private.h"
#include "ml_queue.h"

#include <algorithm>
#include <array>
#include <atomic>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <limits>
#include <type_traits>
#include <set>
#include <string>
#include <unordered_map>
#include <condition_variable>
#include <functional>
#include <mutex>
#include <thread>
#include <utility>
#include <vector>

static constexpr double ML_PI = 3.14159265358979323846;

static int tests_run = 0;
static int tests_failed = 0;

#define ML_TEST_ASSERT(cond, msg) do { \
    tests_run++; \
    if (!(cond)) { \
        fprintf(stderr, "  FAIL: %s (line %d)\n", msg, __LINE__); \
        tests_failed++; \
    } \
} while (0)

#define ML_TEST_ASSERT_DOUBLE_EQ(a, b, eps, msg) do { \
    tests_run++; \
    if (std::fabs((a) - (b)) > (eps)) { \
        fprintf(stderr, "  FAIL: %s (line %d): expected %.10f, got %.10f\n", msg, __LINE__, (double)(b), (double)(a)); \
        tests_failed++; \
    } \
} while (0)

// AcquiredDimension releases its acquired references in its destructor; a copy or a move would release them twice
static_assert(!std::is_copy_constructible<AcquiredDimension>::value &&
              !std::is_copy_assignable<AcquiredDimension>::value &&
              !std::is_move_constructible<AcquiredDimension>::value &&
              !std::is_move_assignable<AcquiredDimension>::value,
              "AcquiredDimension must be neither copyable nor movable");

// Test: diff transform with diff_n=1
// Input: [1, 3, 6, 10, 15, 9, 9, 9, 9]
// Expected diff (high - low with lag 1): [2, 3, 4, 5, -6, 0, 0, 0]
// (last element zeroed)
static void test_features_diff()
{
    fprintf(stderr, "  test_features_diff...\n");

    const size_t n = 9;
    calculated_number_t src[16] = {1, 3, 6, 10, 15, 9, 9, 9, 9};
    calculated_number_t dst[16] = {0};

    std::vector<DSample> pf;
    ml_features_t features = {
        1, 1, 1,    // diff_n=1, smooth_n=1, lag_n=1
        dst, n, src, n
    };

    // ml_features_preprocess calls diff, smooth, lag in sequence.
    // To test diff alone, we use preprocess with smooth_n=1 (no-op smooth)
    // and lag_n=1, sampling_ratio=1.0.
    // After diff with diff_n=1:
    //   src[0..7] = [2, 3, 4, 5, -6, 0, 0, 0], src[8] = 0
    // After smooth with smooth_n=1 (no-op):
    //   unchanged, but last smooth_n=1 elements zeroed: src[8]=0 (already 0)
    // After lag with lag_n=1:
    //   feature vectors: [src[i], src[i+1]] for i in 0..6
    //   n_vectors = 9 - 1 - 1 + 1 - 1 = 7

    ml_features_preprocess(&features, pf, 1.0);

    ML_TEST_ASSERT(pf.size() == 7, "lag should produce 7 feature vectors");
    if (pf.size() >= 1) {
        // First feature vector should be [2, 3]
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](0), 2.0, 1e-9, "pf[0](0) == 2.0");
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](1), 3.0, 1e-9, "pf[0](1) == 3.0");
    }
    if (pf.size() >= 4) {
        // Fourth feature vector should be [5, -6]
        ML_TEST_ASSERT_DOUBLE_EQ(pf[3](0), 5.0, 1e-9, "pf[3](0) == 5.0");
        ML_TEST_ASSERT_DOUBLE_EQ(pf[3](1), -6.0, 1e-9, "pf[3](1) == -6.0");
    }
}

// Test: diff_n=0 means no differencing
static void test_features_no_diff()
{
    fprintf(stderr, "  test_features_no_diff...\n");

    const size_t n = 6;
    calculated_number_t src[16] = {10, 20, 30, 40, 50, 60};
    calculated_number_t dst[16] = {0};

    std::vector<DSample> pf;
    ml_features_t features = {
        0, 1, 1,    // diff_n=0, smooth_n=1, lag_n=1
        dst, n, src, n
    };

    ml_features_preprocess(&features, pf, 1.0);

    // With diff_n=0, smooth_n=1 (no-op), lag_n=1:
    // n_vectors = 6 - 0 - 1 + 1 - 1 = 5
    // But smooth zeros last smooth_n=1 elements, so src[5]=0
    // Feature vectors: [src[i], src[i+1]] for i in 0..3
    // Wait: n = src_n - diff_n - smooth_n + 1 - lag_n = 6 - 0 - 1 + 1 - 1 = 5
    ML_TEST_ASSERT(pf.size() == 5, "no-diff should produce 5 feature vectors");

    if (pf.size() >= 1) {
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](0), 10.0, 1e-9, "pf[0](0) == 10.0");
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](1), 20.0, 1e-9, "pf[0](1) == 20.0");
    }
}

// Test: smoothing with smooth_n=3
static void test_features_smooth()
{
    fprintf(stderr, "  test_features_smooth...\n");

    const size_t n = 9;
    // Use a simple sequence: 1,2,3,4,5,6,7,8,9
    calculated_number_t src[16] = {1, 2, 3, 4, 5, 6, 7, 8, 9};
    calculated_number_t dst[16] = {0};

    std::vector<DSample> pf;
    ml_features_t features = {
        0, 3, 1,    // diff_n=0, smooth_n=3, lag_n=1
        dst, n, src, n
    };

    ml_features_preprocess(&features, pf, 1.0);

    // With diff_n=0: no diff
    // Smooth with smooth_n=3, operating on src_n - diff_n = 9 elements:
    //   Moving average: src[0] = (1+2+3)/3=2, src[1]=(2+3+4)/3=3, ..., src[6]=(7+8+9)/3=8
    //   Last smooth_n=3 elements zeroed: src[6..8]=0
    //   So smoothed: [2, 3, 4, 5, 6, 7, 0, 0, 0]
    //   Wait, the smooth zeros the LAST smooth_n elements from the end of src.
    //   src[(src_n-1)-0]=src[8]=0, src[(src_n-1)-1]=src[7]=0, src[(src_n-1)-2]=src[6]=0
    //   So the smoothed region is src[0..5] = [2, 3, 4, 5, 6, 7]
    // Lag with lag_n=1:
    //   n_vectors = 9 - 0 - 3 + 1 - 1 = 6
    //   Vectors: [src[i], src[i+1]] for i in 0..5

    ML_TEST_ASSERT(pf.size() == 6, "smooth should produce 6 feature vectors");

    if (pf.size() >= 1) {
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](0), 2.0, 1e-9, "pf[0](0) == 2.0 (smoothed)");
        ML_TEST_ASSERT_DOUBLE_EQ(pf[0](1), 3.0, 1e-9, "pf[0](1) == 3.0 (smoothed)");
    }
    if (pf.size() >= 6) {
        ML_TEST_ASSERT_DOUBLE_EQ(pf[5](0), 7.0, 1e-9, "pf[5](0) == 7.0 (smoothed)");
        ML_TEST_ASSERT_DOUBLE_EQ(pf[5](1), 0.0, 1e-9, "pf[5](1) == 0.0 (zeroed by smooth)");
    }
}

// Test: smooth_n=0 is normalized to the same effective smoothing window as
// smooth_n=1, for both training and prediction.
static void test_features_zero_smooth_matches_one()
{
    fprintf(stderr, "  test_features_zero_smooth_matches_one...\n");

    const size_t n = 6;
    calculated_number_t input[16] = {10, 20, 30, 40, 50, 60};

    calculated_number_t src0[16], dst0[16];
    memcpy(src0, input, n * sizeof(calculated_number_t));
    memcpy(dst0, input, n * sizeof(calculated_number_t));
    std::vector<DSample> pf0;
    ml_features_t features0 = {
        0, 0, 1,
        dst0, n, src0, n
    };
    ml_features_preprocess(&features0, pf0, 1.0);

    calculated_number_t src1[16], dst1[16];
    memcpy(src1, input, n * sizeof(calculated_number_t));
    memcpy(dst1, input, n * sizeof(calculated_number_t));
    std::vector<DSample> pf1;
    ml_features_t features1 = {
        0, 1, 1,
        dst1, n, src1, n
    };
    ml_features_preprocess(&features1, pf1, 1.0);

    ML_TEST_ASSERT(pf0.size() == pf1.size(), "smooth_n=0 and smooth_n=1 should produce the same number of vectors");
    for (size_t i = 0; i < pf0.size() && i < pf1.size(); i++) {
        for (size_t j = 0; j < features0.lag_n + 1; j++) {
            char msg[128];
            snprintf(msg, sizeof(msg), "smooth_n=0 should match smooth_n=1 at feature[%zu](%zu)", i, j);
            ML_TEST_ASSERT_DOUBLE_EQ(pf0[i](j), pf1[i](j), 1e-12, msg);
        }
    }

    DSample sample0, sample1;
    memcpy(src0, input, n * sizeof(calculated_number_t));
    memcpy(dst0, input, n * sizeof(calculated_number_t));
    ml_features_preprocess_predict(&features0, sample0);

    memcpy(src1, input, n * sizeof(calculated_number_t));
    memcpy(dst1, input, n * sizeof(calculated_number_t));
    ml_features_preprocess_predict(&features1, sample1);

    for (size_t i = 0; i < features0.lag_n + 1; i++) {
        char msg[128];
        snprintf(msg, sizeof(msg), "prediction smooth_n=0 should match smooth_n=1 at sample(%zu)", i);
        ML_TEST_ASSERT_DOUBLE_EQ(sample0(i), sample1(i), 1e-12, msg);
    }
}

// DSample always has 6 rows. With lag_n < 5 feature extraction writes only
// lag_n + 1 rows, but training and scoring use all 6, so the unused rows must
// be zero in both the training and prediction samples.
//
// The sample is poisoned with NaN first, so a row that is not explicitly zeroed
// fails here instead of passing by luck of a zeroed stack.
static void test_features_unused_rows_are_zero()
{
    fprintf(stderr, "  test_features_unused_rows_are_zero...\n");

    const size_t n = 6;
    const calculated_number_t input[n] = {10, 20, 30, 40, 50, 60};

    for (size_t lag_n = 1; lag_n <= 5; lag_n++) {
        calculated_number_t src[n], dst[n];
        memcpy(src, input, sizeof(src));
        memcpy(dst, input, sizeof(dst));
        ml_features_t features = {
            0, 0, lag_n,
            dst, n, src, n
        };

        DSample sample;
        sample.fill(NAN);
        ml_features_preprocess_predict(&features, sample);

        for (long row = (long)lag_n + 1; row < (long)sample.size(); row++) {
            char msg[128];
            snprintf(msg, sizeof(msg), "prediction sample row %ld must be zero with lag_n=%zu", row, lag_n);
            ML_TEST_ASSERT(sample(row) == 0.0, msg);
        }

        // Training: the worker reuses one vector across dimensions, so
        // emplace_back() constructs into storage that still holds the previous
        // samples. Poison that storage the same way.
        memcpy(src, input, sizeof(src));
        memcpy(dst, input, sizeof(dst));
        std::vector<DSample> pf(n);
        for (auto &ds : pf)
            ds.fill(NAN);
        pf.clear();
        ml_features_preprocess(&features, pf, 1.0);

        ML_TEST_ASSERT(!pf.empty(), "training must produce at least one sample");
        for (size_t i = 0; i < pf.size(); i++) {
            for (long row = (long)lag_n + 1; row < (long)pf[i].size(); row++) {
                char msg[128];
                snprintf(msg, sizeof(msg), "training sample %zu row %ld must be zero with lag_n=%zu", i, row, lag_n);
                ML_TEST_ASSERT(pf[i](row) == 0.0, msg);
            }
        }
    }
}

// Test: full pipeline with default-like params (diff_n=1, smooth_n=3, lag_n=5)
// Validates the feature vector shape and that a round-trip through
// train + score produces sensible anomaly scores.
static void test_full_pipeline()
{
    fprintf(stderr, "  test_full_pipeline...\n");

    // diff_n=1, smooth_n=3, lag_n=5 => n = 1 + 3 + 5 = 9
    const size_t diff_n = 1;
    const size_t smooth_n = 3;
    const size_t lag_n = 5;
    const size_t n = diff_n + smooth_n + lag_n;

    // Generate a "normal" pattern: sine wave with some noise-like variation
    const size_t num_samples = 100;
    calculated_number_t normal_data[100];
    for (size_t i = 0; i < num_samples; i++)
        normal_data[i] = 50.0 + 20.0 * std::sin(2.0 * ML_PI * (double)i / 25.0);

    // Simulate prediction: slide a window of size n over the data,
    // preprocess each window, collect the first feature vector.
    std::vector<DSample> all_features;

    for (size_t start = 0; start + n <= num_samples; start++) {
        calculated_number_t src[128];
        calculated_number_t dst[128];

        memset(src, 0, sizeof(src));
        memcpy(src, &normal_data[start], n * sizeof(calculated_number_t));
        memcpy(dst, src, n * sizeof(calculated_number_t));

        std::vector<DSample> pf;
        ml_features_t features = {
            diff_n, smooth_n, lag_n,
            dst, n, src, n
        };
        ml_features_preprocess(&features, pf, 1.0);

        // With these params:
        // n_vectors = n - diff_n - smooth_n + 1 - lag_n = 9 - 1 - 3 + 1 - 5 = 1
        ML_TEST_ASSERT(pf.size() == 1, "prediction window should produce exactly 1 feature vector");

        if (pf.size() >= 1)
            all_features.push_back(pf[0]);
    }

    ML_TEST_ASSERT(all_features.size() > 2, "should have enough features for kmeans");

    // Train a kmeans model on the normal data
    std::vector<DSample> training_features = std::move(all_features);

    ml_kmeans_t kmeans;
    ml_kmeans_init(&kmeans);
    ml_kmeans_train(&kmeans, training_features, 1000, 0, 100);

    ML_TEST_ASSERT(kmeans.cluster_centers.size() == 2, "kmeans should have 2 cluster centers");
    ML_TEST_ASSERT(kmeans.min_dist < kmeans.max_dist, "min_dist < max_dist after training");

    // Score all training samples — the best score must be 0 (the sample at min_dist)
    // and all training scores must be in [0, 100].
    ml_kmeans_inlined_t inlined_km(kmeans);
    calculated_number_t best_normal_score = 100.0;
    for (size_t i = 0; i < training_features.size(); i++) {
        calculated_number_t s = ml_kmeans_anomaly_score(&inlined_km, training_features[i]);
        ML_TEST_ASSERT(!std::isnan(s), "training sample score should not be NaN");
        ML_TEST_ASSERT(s >= 0.0 && s <= 100.0, "training sample score should be in [0, 100]");
        if (s < best_normal_score)
            best_normal_score = s;
    }
    calculated_number_t normal_score = best_normal_score;
    ML_TEST_ASSERT_DOUBLE_EQ(normal_score, 0.0, 1e-6, "best training sample should score ~0");

    // Create an anomalous sample: extreme spike values unlike the sine wave
    calculated_number_t anomalous_window[9] = {50, 50, 50, 500, 50, 50, 50, 500, 50};
    {
        calculated_number_t src[128], dst[128];
        memset(src, 0, sizeof(src));
        memcpy(src, anomalous_window, n * sizeof(calculated_number_t));
        memcpy(dst, src, n * sizeof(calculated_number_t));

        std::vector<DSample> pf;
        ml_features_t features = {
            diff_n, smooth_n, lag_n,
            dst, n, src, n
        };
        ml_features_preprocess(&features, pf, 1.0);

        if (pf.size() >= 1) {
            calculated_number_t anomaly_score = ml_kmeans_anomaly_score(&inlined_km, pf[0]);
            ML_TEST_ASSERT(!std::isnan(anomaly_score), "anomaly score should not be NaN");
            ML_TEST_ASSERT(anomaly_score > normal_score, "anomalous data should score higher than normal");
        }
    }
}

// Test: kmeans anomaly_score edge cases
static void test_kmeans_scoring()
{
    fprintf(stderr, "  test_kmeans_scoring...\n");

    // Build a simple model with known cluster centers
    ml_kmeans_inlined_t km;
    for (int i = 0; i < 6; i++) {
        km.cluster_centers[0](i) = 0.0;
        km.cluster_centers[1](i) = 10.0;
    }
    km.min_dist = 1.0;
    km.max_dist = 10.0;
    km.after = 0;
    km.before = 100;

    // Sample at cluster center 0 — should score low
    DSample at_center0;
    for (int i = 0; i < 6; i++)
        at_center0(i) = 0.0;

    calculated_number_t score0 = ml_kmeans_anomaly_score(&km, at_center0);
    ML_TEST_ASSERT(!std::isnan(score0), "score at center should not be NaN");

    // Sample at midpoint — should score moderate
    DSample at_mid;
    for (int i = 0; i < 6; i++)
        at_mid(i) = 5.0;

    calculated_number_t score_mid = ml_kmeans_anomaly_score(&km, at_mid);
    ML_TEST_ASSERT(!std::isnan(score_mid), "score at midpoint should not be NaN");

    // Sample far away — should score high (capped at 100)
    DSample far_away;
    for (int i = 0; i < 6; i++)
        far_away(i) = 100.0;

    calculated_number_t score_far = ml_kmeans_anomaly_score(&km, far_away);
    ML_TEST_ASSERT_DOUBLE_EQ(score_far, 100.0, 1e-9, "far away sample should be capped at 100");

    // When min_dist == max_dist, the model is flat and abstains (NaN)
    ml_kmeans_inlined_t km_equal;
    for (int i = 0; i < 6; i++) {
        km_equal.cluster_centers[0](i) = 5.0;
        km_equal.cluster_centers[1](i) = 5.0;
    }
    km_equal.min_dist = 5.0;
    km_equal.max_dist = 5.0;

    calculated_number_t score_eq = ml_kmeans_anomaly_score(&km_equal, at_mid);
    ML_TEST_ASSERT(std::isnan(score_eq), "equal min/max should abstain (NaN)");
}

// Test: a model whose min/max spread is only rounding must abstain (score NaN).
// When every training point sits on a centre (a sparse dimension: zeros plus
// one repeated spike), every point is |C0 - C1| / 2 from the centres on
// average, so max_dist - min_dist is 0 or a few ULP. Dividing by a ULP made
// any sample off the C0-C1 segment score 100. Predict skips NaN scores.
static void test_kmeans_flat_spread_abstains()
{
    fprintf(stderr, "  test_kmeans_flat_spread_abstains...\n");

    // Spike vector taken from a degenerate model found on a production parent.
    const calculated_number_t spike[6] = { 16.40203, 0.9567466666666675, -16.40203, -16.40203, -0.9567466666666675, 0.0 };

    // A tiny blip in a coordinate the spike does not use: off the C0-C1 segment.
    DSample blip;
    for (int i = 0; i < 6; i++)
        blip(i) = 0.0;
    blip(5) = 0.001;

    // Model as stored: zero centre, spike centre, spread of one ULP.
    ml_kmeans_inlined_t km;
    for (int i = 0; i < 6; i++) {
        km.cluster_centers[0](i) = 0.0;
        km.cluster_centers[1](i) = spike[i];
    }
    km.min_dist = 14.220675904568106;
    km.max_dist = std::nextafter(km.min_dist, 100.0);

    calculated_number_t score = ml_kmeans_anomaly_score(&km, blip);
    ML_TEST_ASSERT(std::isnan(score), "1-ULP spread model should abstain for a tiny blip");

    // The same kind of model produced by training.
    std::vector<DSample> training;
    for (int n = 0; n < 200; n++) {
        DSample s;
        for (int i = 0; i < 6; i++)
            s(i) = (n % 67 == 0) ? spike[i] : 0.0;  // 3 spikes: their mean is not exact
        training.push_back(s);
    }

    ml_kmeans_t trained;
    ml_kmeans_init(&trained);
    ml_kmeans_train(&trained, training, 1000, 0, 100);
    ML_TEST_ASSERT(trained.cluster_centers.size() == 2, "degenerate training should still produce 2 centres");
    ML_TEST_ASSERT(trained.max_dist - trained.min_dist < 1e-9 * std::abs(trained.max_dist),
                   "zeros plus one repeated spike should train a rounding-only spread");

    ml_kmeans_inlined_t trained_inlined(trained);
    score = ml_kmeans_anomaly_score(&trained_inlined, blip);
    ML_TEST_ASSERT(std::isnan(score), "trained flat model should abstain for a tiny blip");
    for (const auto &s : training) {
        score = ml_kmeans_anomaly_score(&trained_inlined, s);
        ML_TEST_ASSERT(std::isnan(score), "trained flat model should abstain for its training samples");
    }

    // A small but real spread is still scored, not treated as flat.
    ml_kmeans_inlined_t narrow;
    for (int i = 0; i < 6; i++) {
        narrow.cluster_centers[0](i) = 0.0;
        narrow.cluster_centers[1](i) = 0.0;
    }
    narrow.min_dist = 1.0;
    narrow.max_dist = 1.0 + 1e-6;

    DSample half;
    for (int i = 0; i < 6; i++)
        half(i) = 0.0;
    half(0) = 1.0 + 0.5e-6;

    score = ml_kmeans_anomaly_score(&narrow, half);
    ML_TEST_ASSERT(!std::isnan(score), "score should not be NaN");
    ML_TEST_ASSERT_DOUBLE_EQ(score, 50.0, 1e-3, "a 1e-6 relative spread should still be scored");

    // A negative spread is not flat: it keeps its previous score.
    narrow.min_dist = 2.0;
    narrow.max_dist = 1.0;
    score = ml_kmeans_anomaly_score(&narrow, half);
    ML_TEST_ASSERT(!std::isnan(score), "score should not be NaN");
    ML_TEST_ASSERT_DOUBLE_EQ(score, 100.0, 1e-3, "negative spread should keep its prior score");

    // Non-finite bounds (accepted from children).
    const calculated_number_t inf = std::numeric_limits<calculated_number_t>::infinity();
    narrow.min_dist = inf;
    narrow.max_dist = inf;
    score = ml_kmeans_anomaly_score(&narrow, half);
    ML_TEST_ASSERT(std::isnan(score), "min_dist == max_dist == inf is flat and should abstain");

    narrow.min_dist = -inf;
    score = ml_kmeans_anomaly_score(&narrow, half);
    ML_TEST_ASSERT(std::isnan(score), "min_dist -inf, max_dist +inf should stay NaN (skipped by predict)");
}

// Test: a model whose training distances are all 0 must abstain (score NaN).
// A series repeating every 3 samples is not constant, but with diff_n=1 and
// smooth_n=3 each smoothed difference is x[i+3] - x[i] = 0, so every feature
// is 0. Training used to leave max_dist at its DBL_MIN start value, which the
// flat check missed, so any later change scored 100.
static void test_kmeans_zero_distance_model_abstains()
{
    fprintf(stderr, "  test_kmeans_zero_distance_model_abstains...\n");

    const size_t diff_n = 1;
    const size_t smooth_n = 3;
    const size_t lag_n = 5;
    const size_t n = 60;

    calculated_number_t src[n], dst[n];
    for (size_t i = 0; i < n; i++)
        src[i] = (i % 3 == 1) ? 1.0 : 0.0;
    memcpy(dst, src, sizeof(src));

    std::vector<DSample> training;
    ml_features_t features = {
        diff_n, smooth_n, lag_n,
        dst, n, src, n
    };
    ml_features_preprocess(&features, training, 1.0);
    ML_TEST_ASSERT(training.size() >= 2, "period-3 series should produce training vectors");

    bool all_zero = true;
    for (const auto &s : training)
        for (size_t i = 0; i < s.size(); i++)
            all_zero = all_zero && s(i) == 0.0;
    ML_TEST_ASSERT(all_zero, "period-3 series should produce all-zero features");

    ml_kmeans_t trained;
    ml_kmeans_init(&trained);
    ml_kmeans_train(&trained, training, 1000, 0, 100);
    ML_TEST_ASSERT(trained.min_dist == 0.0 && trained.max_dist == 0.0,
                   "all-zero distances should train equal (0, 0) bounds");

    // A later change in the series.
    DSample change;
    for (size_t i = 0; i < lag_n + 1; i++)
        change(i) = 0.0;
    change(0) = 1.0;

    ml_kmeans_inlined_t trained_inlined(trained);
    calculated_number_t score = ml_kmeans_anomaly_score(&trained_inlined, change);
    ML_TEST_ASSERT(std::isnan(score), "zero-distance model should abstain for a change");

    // The same model as stored by older agents: (0, DBL_MIN).
    trained_inlined.max_dist = std::numeric_limits<calculated_number_t>::min();
    score = ml_kmeans_anomaly_score(&trained_inlined, change);
    ML_TEST_ASSERT(std::isnan(score), "legacy (0, DBL_MIN) model should abstain for a change");
}

// Test: converting an empty ml_kmeans_t must produce deterministic zeroed centers.
static void test_kmeans_inlined_empty_source_is_zero_initialized()
{
    fprintf(stderr, "  test_kmeans_inlined_empty_source_is_zero_initialized...\n");

    ml_kmeans_t empty_km;
    empty_km.cluster_centers.clear();
    empty_km.min_dist = 1.5;
    empty_km.max_dist = 9.5;
    empty_km.after = 11;
    empty_km.before = 22;

    ml_kmeans_inlined_t constructed(empty_km);
    ML_TEST_ASSERT(constructed.after == empty_km.after, "constructed empty model should preserve 'after'");
    ML_TEST_ASSERT(constructed.before == empty_km.before, "constructed empty model should preserve 'before'");
    ML_TEST_ASSERT_DOUBLE_EQ(constructed.min_dist, empty_km.min_dist, 0.0, "constructed empty model should preserve min_dist");
    ML_TEST_ASSERT_DOUBLE_EQ(constructed.max_dist, empty_km.max_dist, 0.0, "constructed empty model should preserve max_dist");
    for (size_t center = 0; center < constructed.cluster_centers.size(); center++) {
        for (size_t i = 0; i < constructed.cluster_centers[center].size(); i++) {
            char msg[160];
            snprintf(msg, sizeof(msg), "constructed empty-source center[%zu](%zu) should be zero", center, i);
            ML_TEST_ASSERT_DOUBLE_EQ(constructed.cluster_centers[center](i), 0.0, 0.0, msg);
        }
    }

    ml_kmeans_inlined_t assigned;
    for (int i = 0; i < 6; i++) {
        assigned.cluster_centers[0](i) = 10.0 + i;
        assigned.cluster_centers[1](i) = 20.0 + i;
    }
    assigned = empty_km;

    ML_TEST_ASSERT(assigned.after == empty_km.after, "assigned empty model should preserve 'after'");
    ML_TEST_ASSERT(assigned.before == empty_km.before, "assigned empty model should preserve 'before'");
    ML_TEST_ASSERT_DOUBLE_EQ(assigned.min_dist, empty_km.min_dist, 0.0, "assigned empty model should preserve min_dist");
    ML_TEST_ASSERT_DOUBLE_EQ(assigned.max_dist, empty_km.max_dist, 0.0, "assigned empty model should preserve max_dist");
    for (size_t center = 0; center < assigned.cluster_centers.size(); center++) {
        for (size_t i = 0; i < assigned.cluster_centers[center].size(); i++) {
            char msg[160];
            snprintf(msg, sizeof(msg), "empty-source center[%zu](%zu) should be zero", center, i);
            ML_TEST_ASSERT_DOUBLE_EQ(assigned.cluster_centers[center](i), 0.0, 0.0, msg);
        }
    }
}

// Test: at the smallest legal input (src_n == diff_n + smooth_n + lag_n),
// ml_features_preprocess yields exactly one feature vector. This guards the
// preprocess boundary that triggers the <2-vectors early-return in
// ml_dimension_train_model. Scope is intentionally limited to preprocess output:
// ml_dimension_train_model itself depends on a live ml_dimension_t (worker, rd,
// rrdset, host, sqlite) and is not unit-testable without significant plumbing.
static void test_features_preprocess_below_min_for_kmeans()
{
    fprintf(stderr, "  test_features_preprocess_below_min_for_kmeans...\n");

    const size_t diff_n = 1;
    const size_t smooth_n = 1;
    const size_t lag_n = 1;
    const size_t src_n = diff_n + smooth_n + lag_n; // 3, the minimum allowed by ml_validate_features_input

    calculated_number_t src[16] = {1.0, 2.0, 3.0};
    calculated_number_t dst[16] = {0};

    std::vector<DSample> pf;
    ml_features_t features = {
        diff_n, smooth_n, lag_n,
        dst, src_n, src, src_n
    };

    ml_features_preprocess(&features, pf, 1.0);

    // n_vectors = src_n - diff_n - smooth_n + 1 - lag_n = 3 - 1 - 1 + 1 - 1 = 1
    ML_TEST_ASSERT(pf.size() == 1, "boundary input should yield exactly 1 feature vector");
    ML_TEST_ASSERT(pf.size() < 2, "<2 vectors must trigger the kmeans-skip early-return in ml_dimension_train_model");
}

// Test: ml_dimension_finalize_constant_state is the shared post-cycle state
// transition used by both the successful-training path and the undersampled
// early-return. It sets mt = CONSTANT, ts = TRAINED, and resets suppression
// counters. Matches the existing master behavior in ml_dimension_update_models.
static void test_dimension_finalize_constant_state()
{
    fprintf(stderr, "  test_dimension_finalize_constant_state...\n");

    ml_dimension_t dim = {};
    spinlock_init(&dim.slock);
    dim.mt = METRIC_TYPE_VARIABLE;
    dim.ts = TRAINING_STATUS_UNTRAINED;
    dim.suppression_anomaly_counter = 7;
    dim.suppression_window_counter = 13;

    // Match the helper's documented contract (caller holds dim->slock).
    spinlock_lock(&dim.slock);
    ml_dimension_finalize_constant_state(&dim);
    spinlock_unlock(&dim.slock);

    ML_TEST_ASSERT(dim.mt == METRIC_TYPE_CONSTANT, "mt must become CONSTANT");
    ML_TEST_ASSERT(dim.ts == TRAINING_STATUS_TRAINED, "ts must become TRAINED");
    ML_TEST_ASSERT(dim.suppression_anomaly_counter == 0, "anomaly counter must reset");
    ML_TEST_ASSERT(dim.suppression_window_counter == 0, "window counter must reset");
}

static void test_chart_update_dimension_counts()
{
    fprintf(stderr, "  test_chart_update_dimension_counts...\n");

    ml_dimension_t dim = {};
    spinlock_init(&dim.slock);

    ml_chart_t chart = {};
    spinlock_init(&chart.mls_spinlock);

    dim.mls = MACHINE_LEARNING_STATUS_DISABLED_DUE_TO_EXCLUDED_CHART;
    dim.mt = METRIC_TYPE_VARIABLE;
    dim.ts = TRAINING_STATUS_TRAINED;
    ml_chart_update_dimension(&chart, &dim, true);
    ML_TEST_ASSERT(chart.mls.num_machine_learning_status_disabled_sp == 1,
                   "excluded dimensions must increment disabled status");
    ML_TEST_ASSERT(chart.mls.num_machine_learning_status_enabled == 0,
                   "excluded dimensions must not increment enabled status");

    ml_chart_reset_stats(&chart);
    dim.mls = MACHINE_LEARNING_STATUS_ENABLED;
    dim.mt = METRIC_TYPE_CONSTANT;
    dim.ts = TRAINING_STATUS_UNTRAINED;
    ml_chart_update_dimension(&chart, &dim, true);
    ML_TEST_ASSERT(chart.mls.num_machine_learning_status_enabled == 1,
                   "constant dimensions must increment enabled status");
    ML_TEST_ASSERT(chart.mls.num_metric_type_constant == 1,
                   "constant dimensions must increment constant metric type");
    ML_TEST_ASSERT(chart.mls.num_training_status_trained == 1,
                   "constant dimensions are counted as trained");
    ML_TEST_ASSERT(chart.mls.num_normal_dimensions == 1,
                   "constant dimensions are counted as normal");
    ML_TEST_ASSERT(chart.mls.num_anomalous_dimensions == 0,
                   "constant dimensions must ignore anomaly input");

    ml_chart_reset_stats(&chart);
    dim.mt = METRIC_TYPE_VARIABLE;
    dim.ts = TRAINING_STATUS_UNTRAINED;
    ml_chart_update_dimension(&chart, &dim, true);
    ML_TEST_ASSERT(chart.mls.num_metric_type_variable == 1,
                   "variable untrained dimensions must increment variable metric type");
    ML_TEST_ASSERT(chart.mls.num_training_status_untrained == 1,
                   "variable untrained dimensions must increment untrained status");
    ML_TEST_ASSERT(chart.mls.num_anomalous_dimensions == 0,
                   "untrained dimensions must not count anomaly input");

    ml_chart_reset_stats(&chart);
    dim.ts = TRAINING_STATUS_TRAINED;
    ml_chart_update_dimension(&chart, &dim, true);
    ML_TEST_ASSERT(chart.mls.num_training_status_trained == 1,
                   "trained dimensions must increment trained status");
    ML_TEST_ASSERT(chart.mls.num_anomalous_dimensions == 1,
                   "trained anomalous dimensions must increment anomalous count");
    ML_TEST_ASSERT(chart.mls.num_normal_dimensions == 0,
                   "trained anomalous dimensions must not increment normal count");

    ml_chart_reset_stats(&chart);
    dim.ts = TRAINING_STATUS_SILENCED;
    ml_chart_update_dimension(&chart, &dim, false);
    ML_TEST_ASSERT(chart.mls.num_training_status_silenced == 1,
                   "silenced dimensions must increment silenced status");
    ML_TEST_ASSERT(chart.mls.num_training_status_trained == 1,
                   "silenced dimensions must also increment trained status");
    ML_TEST_ASSERT(chart.mls.num_normal_dimensions == 1,
                   "silenced normal dimensions must increment normal count");
    ML_TEST_ASSERT(chart.mls.num_anomalous_dimensions == 0,
                   "silenced normal dimensions must not increment anomalous count");
}

// Test: circular buffer linearization produces the same result as std::rotate
static void test_circular_buffer_equivalence()
{
    fprintf(stderr, "  test_circular_buffer_equivalence...\n");

    const size_t diff_n = 1;
    const size_t smooth_n = 3;
    const size_t lag_n = 5;
    const size_t n = diff_n + smooth_n + lag_n;

    // Simulate feeding values into the dimension
    calculated_number_t values[] = {
        1.0, 2.5, 3.7, 4.1, 5.9, 6.3, 7.8, 8.2, 9.0,   // fill buffer (n=9 values)
        10.5, 11.3, 12.8, 13.1, 14.7, 15.2                // 6 more values to rotate
    };
    size_t num_values = sizeof(values) / sizeof(values[0]);

    // Method 1: std::rotate (master approach)
    std::vector<calculated_number_t> cns_rotate;
    std::vector<DSample> rotate_results;

    for (size_t i = 0; i < num_values; i++) {
        if (cns_rotate.size() < n) {
            cns_rotate.push_back(values[i]);
            continue;
        }

        std::rotate(cns_rotate.begin(), cns_rotate.begin() + 1, cns_rotate.end());
        cns_rotate[n - 1] = values[i];

        calculated_number_t src[128], dst[128];
        memset(src, 0, sizeof(src));
        memcpy(src, cns_rotate.data(), n * sizeof(calculated_number_t));
        memcpy(dst, cns_rotate.data(), n * sizeof(calculated_number_t));

        std::vector<DSample> pf;
        ml_features_t features = {
            diff_n, smooth_n, lag_n,
            dst, n, src, n
        };
        ml_features_preprocess(&features, pf, 1.0);

        if (pf.size() >= 1)
            rotate_results.push_back(pf[0]);
    }

    // Method 2: circular buffer (branch approach)
    std::vector<calculated_number_t> cns_circ;
    size_t cns_head = 0;
    std::vector<DSample> circ_results;

    for (size_t i = 0; i < num_values; i++) {
        if (cns_circ.size() < n) {
            cns_circ.push_back(values[i]);
            continue;
        }

        cns_circ[cns_head] = values[i];
        cns_head = (cns_head + 1) % n;

        // Linearize circular buffer
        calculated_number_t src[128], dst[128];
        size_t first_chunk = n - cns_head;
        memcpy(src, cns_circ.data() + cns_head, first_chunk * sizeof(calculated_number_t));
        if (cns_head)
            memcpy(src + first_chunk, cns_circ.data(), cns_head * sizeof(calculated_number_t));
        memcpy(dst, src, n * sizeof(calculated_number_t));

        std::vector<DSample> pf;
        ml_features_t features = {
            diff_n, smooth_n, lag_n,
            dst, n, src, n
        };
        ml_features_preprocess(&features, pf, 1.0);

        if (pf.size() >= 1)
            circ_results.push_back(pf[0]);
    }

    ML_TEST_ASSERT(rotate_results.size() == circ_results.size(),
                   "both methods should produce same number of results");

    for (size_t i = 0; i < rotate_results.size() && i < circ_results.size(); i++) {
        for (size_t j = 0; j < rotate_results[i].size(); j++) {
            char msg[128];
            snprintf(msg, sizeof(msg), "result[%zu](%zu) should match between rotate and circular", i, j);
            ML_TEST_ASSERT_DOUBLE_EQ(rotate_results[i](j), circ_results[i](j), 1e-12, msg);
        }
    }
}

// Test: same_value must compare against the previous newest sample, not the
// oldest slot being overwritten. This locks in the intentional semantic change
// in ml_dimension_predict().
static void test_same_value_uses_newest_sample()
{
    fprintf(stderr, "  test_same_value_uses_newest_sample...\n");

    const size_t n = 5;
    std::vector<calculated_number_t> cns = {7.0, 2.0, 3.0, 4.0, 5.0};
    size_t cns_head = 0;
    calculated_number_t incoming = 7.0;

    // Circular buffer state:
    //   oldest slot being overwritten = cns[cns_head] = 7.0
    //   previous newest sample        = cns[(cns_head + n - 1) % n] = 5.0
    // If we compared against the oldest slot, same_value would be true and we'd
    // miss the transition from 5.0 -> 7.0. Comparing against newest is correct.
    bool old_rotate_equivalent = (cns[cns_head] == incoming);
    size_t newest_idx = (cns_head + n - 1) % n;
    bool new_ring_semantics = (cns[newest_idx] == incoming);

    ML_TEST_ASSERT(old_rotate_equivalent,
                   "oldest-slot comparison should report same_value for this edge case");
    ML_TEST_ASSERT(!new_ring_semantics,
                   "newest-sample comparison should detect the changed incoming value");
}

// Test: ml_features_preprocess with a prediction-sized window produces the same
// feature vector as a manual reimplementation of diff + smooth + extract.
// This validates the preprocessing math and serves as a baseline for verifying
// that any optimized prediction path (e.g. ml_features_preprocess_predict)
// produces identical results.
static void test_preprocess_predict_equivalence()
{
    fprintf(stderr, "  test_preprocess_predict_equivalence...\n");

    struct {
        size_t diff_n, smooth_n, lag_n;
    } param_sets[] = {
        {1, 3, 5},  // default params
        {0, 3, 5},  // no diff
        {1, 1, 5},  // minimal smooth
        {1, 3, 1},  // minimal lag
        {0, 1, 1},  // minimal everything
        {1, 5, 3},  // larger smooth, smaller lag
    };

    // Various input patterns
    auto fill_sine = [](calculated_number_t *buf, size_t n) {
        for (size_t i = 0; i < n; i++)
            buf[i] = 50.0 + 20.0 * std::sin(2.0 * ML_PI * (double)i / 7.0);
    };
    auto fill_ramp = [](calculated_number_t *buf, size_t n) {
        for (size_t i = 0; i < n; i++)
            buf[i] = 1.0 + 0.7 * (double)i;
    };
    auto fill_spike = [](calculated_number_t *buf, size_t n) {
        for (size_t i = 0; i < n; i++)
            buf[i] = (i == n / 2) ? 500.0 : 10.0;
    };

    void (*fillers[])(calculated_number_t *, size_t) = {fill_sine, fill_ramp, fill_spike};
    const char *filler_names[] = {"sine", "ramp", "spike"};

    for (size_t p = 0; p < sizeof(param_sets) / sizeof(param_sets[0]); p++) {
        size_t diff_n = param_sets[p].diff_n;
        size_t smooth_n = param_sets[p].smooth_n;
        size_t lag_n = param_sets[p].lag_n;
        size_t n = diff_n + smooth_n + lag_n;

        for (size_t f = 0; f < 3; f++) {
            calculated_number_t input[128];
            fillers[f](input, n);

            // Path 1: ml_features_preprocess (master prediction path)
            calculated_number_t src1[128], dst1[128];
            memset(src1, 0, sizeof(src1));
            memcpy(src1, input, n * sizeof(calculated_number_t));
            memcpy(dst1, src1, n * sizeof(calculated_number_t));

            std::vector<DSample> pf;
            ml_features_t features1 = {
                diff_n, smooth_n, lag_n,
                dst1, n, src1, n
            };
            ml_features_preprocess(&features1, pf, 1.0);

            // With prediction-sized window: n_vectors = n - diff_n - smooth_n + 1 - lag_n = 1
            char msg[256];
            snprintf(msg, sizeof(msg), "params(%zu,%zu,%zu) %s: preprocess should produce 1 vector",
                     diff_n, smooth_n, lag_n, filler_names[f]);
            ML_TEST_ASSERT(pf.size() == 1, msg);
            if (pf.size() != 1) continue;

            // Path 2: ml_features_preprocess_predict should produce the same
            // prediction-sized feature vector as the training preprocess path.
            calculated_number_t src2[128], dst2[128];
            memset(src2, 0, sizeof(src2));
            memcpy(src2, input, n * sizeof(calculated_number_t));
            memcpy(dst2, src2, n * sizeof(calculated_number_t));

            ml_features_t features2 = {
                diff_n, smooth_n, lag_n,
                dst2, n, src2, n
            };
            DSample predicted_feature;
            ml_features_preprocess_predict(&features2, predicted_feature);

            // Compare: pf[0] from full pipeline must match the direct prediction path.
            for (size_t fi = 0; fi < lag_n + 1; fi++) {
                snprintf(msg, sizeof(msg), "params(%zu,%zu,%zu) %s: feature[%zu] preprocess vs predict",
                         diff_n, smooth_n, lag_n, filler_names[f], fi);
                ML_TEST_ASSERT_DOUBLE_EQ(pf[0](fi), predicted_feature(fi), 1e-12, msg);
            }
        }
    }
}

// Test: constant input values produce zero-diff features and don't cause anomalies
static void test_constant_input()
{
    fprintf(stderr, "  test_constant_input...\n");

    const size_t diff_n = 1;
    const size_t smooth_n = 3;
    const size_t lag_n = 5;
    const size_t n = diff_n + smooth_n + lag_n;

    // All constant values
    calculated_number_t src[16], dst[16];
    for (size_t i = 0; i < n; i++)
        src[i] = 42.0;
    memcpy(dst, src, n * sizeof(calculated_number_t));

    std::vector<DSample> pf;
    ml_features_t features = {
        diff_n, smooth_n, lag_n,
        dst, n, src, n
    };
    ml_features_preprocess(&features, pf, 1.0);

    ML_TEST_ASSERT(pf.size() == 1, "constant input should produce 1 feature vector");

    // With diff_n=1 on constant input, all diffs are 0.
    // After smooth, still all 0. Feature vector should be all zeros.
    if (pf.size() >= 1) {
        for (size_t i = 0; i < lag_n + 1; i++) {
            char msg[128];
            snprintf(msg, sizeof(msg), "constant input: feature[%zu] should be 0", i);
            ML_TEST_ASSERT_DOUBLE_EQ(pf[0](i), 0.0, 1e-12, msg);
        }
    }

    // All-zero feature with diff_n=0 should preserve the constant value
    calculated_number_t src2[16], dst2[16];
    for (size_t i = 0; i < n; i++)
        src2[i] = 42.0;
    memcpy(dst2, src2, n * sizeof(calculated_number_t));

    std::vector<DSample> pf2;
    ml_features_t features2 = {
        0, smooth_n, lag_n,
        dst2, n, src2, n
    };
    ml_features_preprocess(&features2, pf2, 1.0);

    // With diff_n=0, smooth on constant values gives the same constant.
    // Feature vector should be all 42.0.
    if (pf2.size() >= 1) {
        for (size_t i = 0; i < lag_n + 1; i++) {
            char msg[128];
            snprintf(msg, sizeof(msg), "constant no-diff: feature[%zu] should be 42", i);
            ML_TEST_ASSERT_DOUBLE_EQ(pf2[0](i), 42.0, 1e-9, msg);
        }
    }

    // Simulate same_value detection with circular buffer
    // Feed the same value repeatedly — same_value should be true every time
    std::vector<calculated_number_t> cns;
    size_t cns_head = 0;
    bool all_same = true;

    for (size_t i = 0; i < n + 10; i++) {
        calculated_number_t value = 42.0;

        if (cns.size() < n) {
            cns.push_back(value);
            continue;
        }

        size_t newest_idx = (cns_head + n - 1) % n;
        bool same_value = (cns[newest_idx] == value);
        cns[cns_head] = value;
        cns_head = (cns_head + 1) % n;

        if (!same_value)
            all_same = false;
    }
    ML_TEST_ASSERT(all_same, "constant input should always detect same_value");

    // Now feed a different value — same_value should be false
    {
        calculated_number_t value = 99.0;
        size_t newest_idx = (cns_head + n - 1) % n;
        bool same_value = (cns[newest_idx] == value);
        ML_TEST_ASSERT(!same_value, "different value should not detect same_value");
    }
}

// Test: various parameter combinations produce correctly sized outputs
static void test_parameter_combinations()
{
    fprintf(stderr, "  test_parameter_combinations...\n");

    struct {
        size_t diff_n, smooth_n, lag_n;
        size_t expected_vectors;  // from a window of size diff_n + smooth_n + lag_n
    } cases[] = {
        // n_vectors = n - diff_n - smooth_n + 1 - lag_n
        // For prediction-sized window (n = diff_n + smooth_n + lag_n):
        // n_vectors = (diff_n + smooth_n + lag_n) - diff_n - smooth_n + 1 - lag_n = 1
        {0, 1, 1, 1},
        {0, 1, 2, 1},
        {0, 1, 3, 1},
        {0, 1, 5, 1},
        {0, 2, 5, 1},
        {0, 3, 5, 1},
        {0, 5, 5, 1},
        {1, 1, 1, 1},
        {1, 1, 5, 1},
        {1, 2, 5, 1},
        {1, 3, 5, 1},
        {1, 5, 5, 1},
        {1, 3, 1, 1},
        {1, 3, 3, 1},
        {1, 5, 3, 1},
    };

    for (size_t c = 0; c < sizeof(cases) / sizeof(cases[0]); c++) {
        size_t diff_n = cases[c].diff_n;
        size_t smooth_n = cases[c].smooth_n;
        size_t lag_n = cases[c].lag_n;
        size_t n = diff_n + smooth_n + lag_n;

        // Fill with a sine wave to get non-trivial values
        calculated_number_t src[128], dst[128];
        memset(src, 0, sizeof(src));
        for (size_t i = 0; i < n; i++)
            src[i] = 10.0 + 5.0 * std::sin(2.0 * ML_PI * (double)i / (double)n);
        memcpy(dst, src, n * sizeof(calculated_number_t));

        std::vector<DSample> pf;
        ml_features_t features = {
            diff_n, smooth_n, lag_n,
            dst, n, src, n
        };
        ml_features_preprocess(&features, pf, 1.0);

        char msg[256];
        snprintf(msg, sizeof(msg), "params(%zu,%zu,%zu): expected %zu vectors, got %zu",
                 diff_n, smooth_n, lag_n, cases[c].expected_vectors, pf.size());
        ML_TEST_ASSERT(pf.size() == cases[c].expected_vectors, msg);

        if (pf.size() >= 1) {
            // Verify no NaN/Inf in the lag_n+1 active feature elements
            bool has_nan_inf = false;
            for (size_t fi = 0; fi < lag_n + 1; fi++) {
                if (std::isnan(pf[0](fi)) || std::isinf(pf[0](fi)))
                    has_nan_inf = true;
            }
            snprintf(msg, sizeof(msg), "params(%zu,%zu,%zu): no NaN/Inf in features",
                     diff_n, smooth_n, lag_n);
            ML_TEST_ASSERT(!has_nan_inf, msg);
        }

        // With a larger window, verify we get more vectors
        size_t large_n = n + 10;
        calculated_number_t src_large[128], dst_large[128];
        memset(src_large, 0, sizeof(src_large));
        for (size_t i = 0; i < large_n; i++)
            src_large[i] = 10.0 + 5.0 * std::sin(2.0 * ML_PI * (double)i / (double)large_n);
        memcpy(dst_large, src_large, large_n * sizeof(calculated_number_t));

        std::vector<DSample> pf_large;
        ml_features_t features_large = {
            diff_n, smooth_n, lag_n,
            dst_large, large_n, src_large, large_n
        };
        ml_features_preprocess(&features_large, pf_large, 1.0);

        size_t expected_large = large_n - diff_n - smooth_n + 1 - lag_n;
        snprintf(msg, sizeof(msg), "params(%zu,%zu,%zu) large window: expected %zu vectors",
                 diff_n, smooth_n, lag_n, expected_large);
        ML_TEST_ASSERT(pf_large.size() == expected_large, msg);
    }
}

// Test: timestamps > INT32_MAX must survive serialize -> deserialize unchanged.
// Models keep them as uint32_t, so they must not go through a signed 32-bit type.
static void test_kmeans_timestamp_roundtrip()
{
    fprintf(stderr, "  test_kmeans_timestamp_roundtrip...\n");

    // 3 000 000 000 > INT32_MAX (2 147 483 647). On 32-bit time_t the value
    // doesn't fit, so skip — the guard would correctly reject it on the way in.
    if (sizeof(time_t) < 8) {
        fprintf(stderr, "    skipped (time_t is 32-bit on this platform)\n");
        return;
    }

    const time_t large_after  = (time_t) 3000000000LL;
    const time_t large_before = (time_t) 3000003600LL;

    ml_kmeans_inlined_t original;
    for (int i = 0; i < 6; i++) {
        original.cluster_centers[0](i) = (double)(i + 1);
        original.cluster_centers[1](i) = (double)(i + 7);
    }
    original.min_dist = 1.5;
    original.max_dist = 9.5;
    original.after    = (uint32_t) large_after;
    original.before   = (uint32_t) large_before;

    BUFFER *wb = buffer_create(0, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    ml_kmeans_serialize(&original, wb);
    buffer_json_finalize(wb);

    struct json_object *root = json_tokener_parse(buffer_tostring(wb));
    ML_TEST_ASSERT(root != NULL, "round-trip: serialized output must be valid JSON");

    if (root) {
        ml_kmeans_inlined_t result;

        bool ok = ml_kmeans_deserialize(&result, root);
        ML_TEST_ASSERT(ok, "round-trip: deserialize must succeed for large timestamp");

        if (ok) {
            ML_TEST_ASSERT(result.after  == large_after,
                           "round-trip: 'after' must survive unchanged (> INT32_MAX)");
            ML_TEST_ASSERT(result.before == large_before,
                           "round-trip: 'before' must survive unchanged (> INT32_MAX)");
        }

        json_object_put(root);
    }

    buffer_free(wb);
}

// Test: deserialize must reject models with times that a model cannot store,
// and accept both ends of the range.
static void test_kmeans_timestamp_rejection()
{
    fprintf(stderr, "  test_kmeans_timestamp_rejection...\n");

    // Build a fully-valid kmeans JSON object and then override one timestamp
    // field to an invalid value, verifying that ml_kmeans_deserialize rejects it.
    auto make_full_root = [](int64_t after_val, int64_t before_val) -> struct json_object * {
        struct json_object *r = json_object_new_object();
        json_object_object_add(r, "after",    json_object_new_int64(after_val));
        json_object_object_add(r, "before",   json_object_new_int64(before_val));
        json_object_object_add(r, "min_dist", json_object_new_double(1.0));
        json_object_object_add(r, "max_dist", json_object_new_double(9.0));

        struct json_object *cc = json_object_new_array();
        for (int c = 0; c < 2; c++) {
            struct json_object *cv = json_object_new_array();
            for (int i = 0; i < 6; i++)
                json_object_array_add(cv, json_object_new_double((double)(c * 6 + i + 1)));
            json_object_array_add(cc, cv);
        }
        json_object_object_add(r, "cluster_centers", cc);
        return r;
    };

    const int64_t last = sizeof(time_t) < 8 ? (int64_t) INT32_MAX : (int64_t) UINT32_MAX;

    const struct { int64_t after, before; bool ok; const char *msg; } cases[] = {
        { 0,          100,       true,  "a model that starts at 0 must be accepted" },
        { last - 100, last,      true,  "a model that ends at the last storable second must be accepted" },
        { -1,         100,       false, "negative 'after' must be rejected" },
        { 100,        -1,        false, "negative 'before' must be rejected" },
        { last + 1,   last,      false, "'after' past the last storable second must be rejected" },
        { 100,        last + 1,  false, "'before' past the last storable second must be rejected" },
        { 100,        INT64_MAX, false, "INT64_MAX must be rejected" },
    };

    for (const auto &c : cases) {
        struct json_object *r = make_full_root(c.after, c.before);
        ml_kmeans_inlined_t km;
        bool ok = ml_kmeans_deserialize(&km, r);
        ML_TEST_ASSERT(ok == c.ok, c.msg);
        if (ok && c.ok)
            ML_TEST_ASSERT((int64_t) km.after == c.after && (int64_t) km.before == c.before,
                           "accepted times must survive unchanged");
        json_object_put(r);
    }
}

static void test_kmeans_model_times()
{
    fprintf(stderr, "  test_kmeans_model_times...\n");

    // A clock near 1970 keeps distinct, ordered times, and the delete cutoff goes below 0 instead of wrapping around.
    ml_kmeans_t km;
    km.after = 1000;
    km.before = 4600;
    ml_kmeans_inlined_t early(km);
    ML_TEST_ASSERT(early.after == 1000 && early.before == 4600, "early times must be kept as they are");
    ML_TEST_ASSERT(ml_models_delete_before(early, 18, 10800) == (time_t) 4600 - 18 * 10800,
                   "the delete cutoff must not underflow");

    ml_kmeans_t back(early);
    ML_TEST_ASSERT(back.after == km.after && back.before == km.before, "conversion back must restore the times");

    // Local training cannot refuse a model: both conversions clamp instead of wrapping around.
    km.after = -10;
    km.before = -5;
    ml_kmeans_inlined_t constructed(km);
    ML_TEST_ASSERT(constructed.after == 0 && constructed.before == 0, "the constructor must clamp negative times to 0");
    early = km;
    ML_TEST_ASSERT(early.after == 0 && early.before == 0, "the assignment must clamp negative times to 0");
    ML_TEST_ASSERT(ml_model_time_clamped(INT64_MAX) == UINT32_MAX, "local times past the range must clamp to its end");
}

static void test_downstream_model_short_circuit_and_requeue()
{
    fprintf(stderr, "  test_downstream_model_short_circuit_and_requeue...\n");

    enum ml_worker_result worker_res = ML_WORKER_RESULT_OK;
    bool should_short_circuit = ml_dimension_train_model_precheck(METRIC_TYPE_VARIABLE,
                                                                  true,
                                                                  false,
                                                                  &worker_res);
    ML_TEST_ASSERT(should_short_circuit,
                   "downstream-supplied dimensions should short-circuit local training");
    ML_TEST_ASSERT(worker_res == ML_WORKER_RESULT_DOWNSTREAM_MODEL_SUPPLIED,
                   "downstream-supplied dimensions should short-circuit local training");
    ML_TEST_ASSERT(!ml_should_requeue_create_new_model(worker_res),
                   "downstream-supplied result should stop CREATE_NEW_MODEL requeueing");

    worker_res = ML_WORKER_RESULT_OK;
    should_short_circuit = ml_dimension_train_model_precheck(METRIC_TYPE_CONSTANT,
                                                             true,
                                                             false,
                                                             &worker_res);
    ML_TEST_ASSERT(should_short_circuit,
                   "constant downstream-supplied dimensions should short-circuit local training");
    ML_TEST_ASSERT(worker_res == ML_WORKER_RESULT_DOWNSTREAM_MODEL_SUPPLIED,
                   "constant downstream-supplied dimensions should drain CREATE_NEW_MODEL items");
    ML_TEST_ASSERT(!ml_should_requeue_create_new_model(worker_res),
                   "constant downstream-supplied result should stop CREATE_NEW_MODEL requeueing");

    worker_res = ML_WORKER_RESULT_OK;
    should_short_circuit = ml_dimension_train_model_precheck(METRIC_TYPE_VARIABLE,
                                                             false,
                                                             false,
                                                             &worker_res);
    ML_TEST_ASSERT(!should_short_circuit,
                   "dimensions without downstream models should continue to training");
    ML_TEST_ASSERT(ml_should_requeue_create_new_model(ML_WORKER_RESULT_OK),
                   "ordinary training results should keep CREATE_NEW_MODEL items requeueing");

    worker_res = ML_WORKER_RESULT_OK;
    should_short_circuit = ml_dimension_train_model_precheck(METRIC_TYPE_VARIABLE,
                                                             false,
                                                             true,
                                                             &worker_res);
    ML_TEST_ASSERT(should_short_circuit,
                   "training-in-progress dimensions should short-circuit local training");
    ML_TEST_ASSERT(worker_res == ML_WORKER_RESULT_TRAINING_IN_PROGRESS,
                   "training-in-progress dimensions should report the distinct result");
    ML_TEST_ASSERT(ml_should_requeue_create_new_model(worker_res),
                   "training-in-progress result should keep CREATE_NEW_MODEL items requeueing "
                   "so the dim stays in the periodic retrain cycle");
}

static void test_reset_generation_cancels_model_publish()
{
    fprintf(stderr, "  test_reset_generation_cancels_model_publish...\n");

    bool training_in_progress = true;
    bool should_publish = ml_should_publish_model_update(true, 8, 7, false, &training_in_progress);
    ML_TEST_ASSERT(!should_publish,
                   "generation mismatch should cancel model publication");
    ML_TEST_ASSERT(!training_in_progress,
                   "generation mismatch should clear training_in_progress");

    training_in_progress = true;
    should_publish = ml_should_publish_model_update(false, 7, 7, false, &training_in_progress);
    ML_TEST_ASSERT(!should_publish,
                   "stopped hosts should cancel model publication");
    ML_TEST_ASSERT(!training_in_progress,
                   "stopped-host cancellation should clear training_in_progress");

    training_in_progress = true;
    should_publish = ml_should_publish_model_update(true, 7, 7, false, &training_in_progress);
    ML_TEST_ASSERT(should_publish,
                   "matching generation on a running host should allow model publication");
    ML_TEST_ASSERT(training_in_progress,
                   "successful publication path should leave training_in_progress unchanged");

    should_publish = ml_should_publish_model_update(true, 7, 7, false, nullptr);
    ML_TEST_ASSERT(should_publish, "a downstream install (no training flag to clear) is published");
}

// Test: the inline cns ring in ml_dimension_t.
//
// The prediction history used to be a std::vector whose size() carried the
// warmup progress; it is now an inline array plus an explicit cns_count. Every
// site that used to cns.clear() must zero BOTH cns_count and cns_head. Zeroing
// cns_head alone would leave stale history readable and would let the very next
// sample be scored as if the ring were still full.
//
// test_circular_buffer_equivalence() above models the ring with a local vector
// and would pass even if the real ring were broken, so this test drives the
// real ml_dimension_predict() instead.
static void test_cns_ring_reset_semantics()
{
    fprintf(stderr, "  test_cns_ring_reset_semantics...\n");

    // Saved so the test does not leak configuration into its neighbours.
    unsigned saved_diff_n = Cfg.diff_n;
    unsigned saved_lag_n = Cfg.lag_n;
    size_t saved_smooth = Cfg.max_samples_to_smooth;
    size_t saved_suppression_window = Cfg.suppression_window;
    size_t saved_suppression_threshold = Cfg.suppression_threshold;
    time_t saved_profile_update_every = nd_profile.update_every;

    Cfg.diff_n = 1;
    Cfg.lag_n = 5;
    Cfg.max_samples_to_smooth = 3;
    // Large enough that nothing in this test can reach TRAINING_STATUS_SILENCED.
    Cfg.suppression_window = 1000000;
    Cfg.suppression_threshold = 1000000;
    nd_profile.update_every = 1;

    RRDSET st = {};
    st.update_every = 1;   // <= nd_profile.update_every, so smoothing window is max(3,1)=3

    RRDDIM rd = {};
    rd.rrdset = &st;

    ml_dimension_t dim = {};
    spinlock_init(&dim.slock);
    dim.rd = &rd;
    dim.mls = MACHINE_LEARNING_STATUS_ENABLED;
    dim.mt = METRIC_TYPE_CONSTANT;
    dim.ts = TRAINING_STATUS_UNTRAINED;

    const unsigned n = Cfg.diff_n + 3 + Cfg.lag_n;   // 9
    ML_TEST_ASSERT(n <= ML_DIMENSION_MAX_CNS, "test n must fit the inline ring");

    // suppression_window_counter is incremented only on the full-ring path, so
    // it is an exact count of "this sample was scored rather than buffered".
    #define SCORED (dim.suppression_window_counter)

    // --- warmup: the first n samples buffer and do not score --------------
    for (unsigned i = 0; i < n; i++) {
        (void) ml_dimension_predict(&dim, 100.0, true);
        ML_TEST_ASSERT(dim.cns_count == i + 1, "warmup must grow cns_count by one per sample");
        ML_TEST_ASSERT(dim.cns_head == 0, "cns_head must stay 0 until the ring first fills");
        ML_TEST_ASSERT(SCORED == 0, "warmup samples must not be scored");
    }

    // --- first full-ring sample scores ------------------------------------
    (void) ml_dimension_predict(&dim, 100.0, true);
    ML_TEST_ASSERT(SCORED == 1, "the sample after warmup must be scored");
    ML_TEST_ASSERT(dim.cns_count == n, "cns_count must saturate at n");
    ML_TEST_ASSERT(dim.cns_head == 1, "cns_head must advance once the ring is full");
    ML_TEST_ASSERT(dim.mt == METRIC_TYPE_CONSTANT, "a repeated value must leave mt CONSTANT");

    // A differing value must be detected against the NEWEST sample.
    (void) ml_dimension_predict(&dim, 200.0, true);
    ML_TEST_ASSERT(dim.mt == METRIC_TYPE_VARIABLE, "a changed value must set mt VARIABLE");
    ML_TEST_ASSERT(SCORED == 2, "the changed sample must also be scored");

    // --- missing-data reset: BOTH fields must be zeroed --------------------
    (void) ml_dimension_predict(&dim, 0.0, false);
    ML_TEST_ASSERT(dim.cns_count == 0, "a missing sample must reset cns_count");
    ML_TEST_ASSERT(dim.cns_head == 0, "a missing sample must reset cns_head");

    // The regression this test exists for: with cns_count reset, the next n
    // samples must warm up again. If only cns_head had been reset, the very
    // next sample would take the full-ring path and score against stale history.
    for (unsigned i = 0; i < n; i++) {
        (void) ml_dimension_predict(&dim, 300.0, true);
        ML_TEST_ASSERT(SCORED == 2, "samples after a reset must warm up, not score");
    }
    (void) ml_dimension_predict(&dim, 300.0, true);
    ML_TEST_ASSERT(SCORED == 3, "scoring must resume once the ring refills");

    // --- window-change reset while the ring is wrapped --------------------
    ML_TEST_ASSERT(dim.cns_head != 0, "precondition: the ring must be wrapped here");
    Cfg.max_samples_to_smooth = 5;                     // n becomes 1 + 5 + 5 = 11
    const unsigned n2 = Cfg.diff_n + 5 + Cfg.lag_n;
    ML_TEST_ASSERT(n2 <= ML_DIMENSION_MAX_CNS, "widened n must still fit the inline ring");

    for (unsigned i = 0; i < n2; i++) {
        (void) ml_dimension_predict(&dim, 400.0, true);
        ML_TEST_ASSERT(SCORED == 3, "a window change with wrapped state must restart warmup");
    }
    (void) ml_dimension_predict(&dim, 400.0, true);
    ML_TEST_ASSERT(SCORED == 4, "scoring must resume at the new window size");
    ML_TEST_ASSERT(dim.cns_count == n2, "cns_count must saturate at the new n");

    #undef SCORED

    Cfg.diff_n = saved_diff_n;
    Cfg.lag_n = saved_lag_n;
    Cfg.max_samples_to_smooth = saved_smooth;
    Cfg.suppression_window = saved_suppression_window;
    Cfg.suppression_threshold = saved_suppression_threshold;
    nd_profile.update_every = saved_profile_update_every;
}

// Test: in ml_dimension_predict() a flat model abstains instead of vetoing.
// Predict returns false at the first model scoring below the threshold, so a
// flat model scoring 0 used to keep its dimension from ever being anomalous,
// even when every real model agreed on an anomaly.
static void test_predict_flat_model_abstains()
{
    fprintf(stderr, "  test_predict_flat_model_abstains...\n");

    unsigned saved_diff_n = Cfg.diff_n;
    unsigned saved_lag_n = Cfg.lag_n;
    size_t saved_smooth = Cfg.max_samples_to_smooth;
    size_t saved_suppression_window = Cfg.suppression_window;
    size_t saved_suppression_threshold = Cfg.suppression_threshold;
    double saved_threshold = Cfg.dimension_anomaly_score_threshold;
    time_t saved_profile_update_every = nd_profile.update_every;

    Cfg.diff_n = 1;
    Cfg.lag_n = 5;
    Cfg.max_samples_to_smooth = 3;
    Cfg.suppression_window = 1000000;
    Cfg.suppression_threshold = 1000000;
    Cfg.dimension_anomaly_score_threshold = 0.99;
    nd_profile.update_every = 1;

    RRDSET st = {};
    st.update_every = 1;

    RRDDIM rd = {};
    rd.rrdset = &st;

    // Both models have their centres at 0. The flat one has equal bounds; the
    // real one scores 0 for a steady series and 100 for a jump.
    ml_kmeans_inlined_t flat;
    ml_kmeans_inlined_t real;
    for (auto *km : { &flat, &real }) {
        for (auto &cc : km->cluster_centers) {
            for (int i = 0; i < 6; i++)
                cc(i) = 0.0;
        }
    }
    flat.min_dist = 5.0;
    flat.max_dist = 5.0;
    real.min_dist = 0.0;
    real.max_dist = 1.0;

    const unsigned n = Cfg.diff_n + 3 + Cfg.lag_n;
    struct {
        const char *name;
        std::vector<ml_kmeans_inlined_t> models;
        bool jump_anomalous;
    } cases[] = {
        { "flat then real", { flat, real }, true },
        { "real then flat", { real, flat }, true },
        { "flat only", { flat }, false },
    };

    for (auto &c : cases) {
        ml_dimension_t dim = {};
        spinlock_init(&dim.slock);
        dim.rd = &rd;
        dim.mls = MACHINE_LEARNING_STATUS_ENABLED;
        dim.mt = METRIC_TYPE_CONSTANT;
        dim.ts = TRAINING_STATUS_TRAINED;
        dim.km_contexts = c.models;

        // Warm up the ring, then score one more steady sample.
        bool anomalous = false;
        for (unsigned i = 0; i <= n; i++)
            anomalous = ml_dimension_predict(&dim, 100.0, true);
        ML_TEST_ASSERT(dim.suppression_window_counter == 1, "the sample after warmup must be scored");
        ML_TEST_ASSERT(!anomalous, "a steady sample must not be anomalous");

        anomalous = ml_dimension_predict(&dim, 1000.0, true);
        if (c.jump_anomalous)
            ML_TEST_ASSERT(anomalous, "a flat model must not veto the real model's anomaly");
        else
            ML_TEST_ASSERT(!anomalous, "a dimension with only flat models must not be anomalous");
        if (anomalous != c.jump_anomalous)
            fprintf(stderr, "    case: %s\n", c.name);
    }

    Cfg.diff_n = saved_diff_n;
    Cfg.lag_n = saved_lag_n;
    Cfg.max_samples_to_smooth = saved_smooth;
    Cfg.suppression_window = saved_suppression_window;
    Cfg.suppression_threshold = saved_suppression_threshold;
    Cfg.dimension_anomaly_score_threshold = saved_threshold;
    nd_profile.update_every = saved_profile_update_every;
}

// Test: the configured dimension anomaly score threshold is kept within the
// range prediction can reach. A model's score is capped at 100 and a dimension
// is anomalous only when every model scores at least 100 * threshold, so a
// threshold above 1.0 used to disable anomaly detection without a word.
static void test_dimension_anomaly_score_threshold_range()
{
    fprintf(stderr, "  test_dimension_anomaly_score_threshold_range...\n");

    const double inf = std::numeric_limits<double>::infinity();
    struct {
        double configured;
        double effective;
    } cases[] = {
        { 0.99, 0.99 },
        { 0.01, 0.01 },
        { 1.00, 1.00 },
        { 1.01, 1.00 },
        { 5.00, 1.00 },
        { 0.005, 0.01 },
        { -1.0, 0.01 },
        { inf, 1.00 },
        { -inf, 0.01 },
        { std::numeric_limits<double>::quiet_NaN(), 0.99 },
    };

    for (auto &c : cases) {
        double effective = ml_config_dimension_anomaly_score_threshold(c.configured);
        ML_TEST_ASSERT(effective == c.effective, "unexpected effective dimension anomaly score threshold");
        if (effective != c.effective)
            fprintf(stderr, "    configured %f: expected %f, got %f\n", c.configured, c.effective, effective);
    }
}

// Test: every accepted dimension anomaly score threshold can flag an anomaly.
// The fixture is test_predict_flat_model_abstains()'s real model: it scores 0
// for a steady series and is capped at 100 for a jump.
static void test_predict_max_threshold_flags_anomaly()
{
    fprintf(stderr, "  test_predict_max_threshold_flags_anomaly...\n");

    unsigned saved_diff_n = Cfg.diff_n;
    unsigned saved_lag_n = Cfg.lag_n;
    size_t saved_smooth = Cfg.max_samples_to_smooth;
    size_t saved_suppression_window = Cfg.suppression_window;
    size_t saved_suppression_threshold = Cfg.suppression_threshold;
    double saved_threshold = Cfg.dimension_anomaly_score_threshold;
    time_t saved_profile_update_every = nd_profile.update_every;

    Cfg.diff_n = 1;
    Cfg.lag_n = 5;
    Cfg.max_samples_to_smooth = 3;
    Cfg.suppression_window = 1000000;
    Cfg.suppression_threshold = 1000000;
    nd_profile.update_every = 1;

    RRDSET st = {};
    st.update_every = 1;

    RRDDIM rd = {};
    rd.rrdset = &st;

    ml_kmeans_inlined_t real;
    for (auto &cc : real.cluster_centers) {
        for (int i = 0; i < 6; i++)
            cc(i) = 0.0;
    }
    real.min_dist = 0.0;
    real.max_dist = 1.0;

    const unsigned n = Cfg.diff_n + 3 + Cfg.lag_n;
    const double configured[] = { 0.99, 1.00, 5.00 };

    for (double c : configured) {
        Cfg.dimension_anomaly_score_threshold = ml_config_dimension_anomaly_score_threshold(c);

        ml_dimension_t dim = {};
        spinlock_init(&dim.slock);
        dim.rd = &rd;
        dim.mls = MACHINE_LEARNING_STATUS_ENABLED;
        dim.mt = METRIC_TYPE_CONSTANT;
        dim.ts = TRAINING_STATUS_TRAINED;
        dim.km_contexts = { real };

        bool anomalous = false;
        for (unsigned i = 0; i <= n; i++)
            anomalous = ml_dimension_predict(&dim, 100.0, true);
        ML_TEST_ASSERT(dim.suppression_window_counter == 1, "the sample after warmup must be scored");
        ML_TEST_ASSERT(!anomalous, "a steady sample must not be anomalous");

        anomalous = ml_dimension_predict(&dim, 1000.0, true);
        ML_TEST_ASSERT(anomalous, "a jump scoring 100 must be anomalous at every accepted threshold");
        if (!anomalous)
            fprintf(stderr, "    configured threshold: %f\n", c);
    }

    Cfg.diff_n = saved_diff_n;
    Cfg.lag_n = saved_lag_n;
    Cfg.max_samples_to_smooth = saved_smooth;
    Cfg.suppression_window = saved_suppression_window;
    Cfg.suppression_threshold = saved_suppression_threshold;
    Cfg.dimension_anomaly_score_threshold = saved_threshold;
    nd_profile.update_every = saved_profile_update_every;
}

// Test: ml_chart_stats_add() must accumulate EVERY field of
// ml_machine_learning_stats_t.
//
// The struct is rolled up twice -- dimension -> chart and chart -> host. The
// chart -> host step used to be a hand-rolled copy of this function's field
// list, and when num_dimensions_with_models was added to one enumeration but
// not the other, the counter published a permanent zero at host level while
// looking correct everywhere else.
//
// This test does not enumerate the fields, because a second enumeration is the
// bug. Every member is uint32_t, so it treats the struct's object
// representation as an array of uint32_t: add a field and forget the
// accumulator and this fails immediately.
//
// The copies go through memcpy rather than a reinterpret_cast<uint32_t *> walk:
// indexing one member's pointer across the following members is not valid array
// pointer arithmetic, so the cast version was undefined behaviour that an
// optimiser or sanitiser could turn into a silently passing guard.
static void test_chart_stats_add_covers_every_field()
{
    fprintf(stderr, "  test_chart_stats_add_covers_every_field...\n");

    static_assert(std::is_trivially_copyable<ml_machine_learning_stats_t>::value,
                  "stats struct must be trivially copyable for this test to copy its representation");
    // has_unique_object_representations is C++17-only; USE_CXX_11 builds skip
    // the padding check and keep the memcpy round-trip below.
#if __cplusplus >= 201703L
    static_assert(std::has_unique_object_representations<ml_machine_learning_stats_t>::value,
                  "stats struct must have no padding for this test to walk it as uint32_t");
#endif
    static_assert(sizeof(ml_machine_learning_stats_t) % sizeof(uint32_t) == 0,
                  "stats struct must be a whole number of uint32_t fields for this test to walk it");
    constexpr size_t nfields = sizeof(ml_machine_learning_stats_t) / sizeof(uint32_t);

    std::array<uint32_t, nfields> words;
    for (size_t i = 0; i < nfields; i++)
        words[i] = (uint32_t)(i + 1);

    ml_machine_learning_stats_t src = {};
    memcpy(&src, words.data(), sizeof(src));

    ml_machine_learning_stats_t dst = {};
    ml_chart_stats_add(&dst, src);

    std::array<uint32_t, nfields> got;
    memcpy(got.data(), &dst, sizeof(dst));
    for (size_t i = 0; i < nfields; i++)
        ML_TEST_ASSERT(got[i] == (uint32_t)(i + 1),
                       "every stats field must be accumulated (one is missing from ml_chart_stats_add)");

    // Accumulating is additive, not assignment.
    ml_chart_stats_add(&dst, src);
    memcpy(got.data(), &dst, sizeof(dst));
    for (size_t i = 0; i < nfields; i++)
        ML_TEST_ASSERT(got[i] == (uint32_t)(2 * (i + 1)),
                       "ml_chart_stats_add must add, not overwrite");
}

// ---- create-model queue: pass ordering -------------------------------------------------------------------------
//
// The key function used by the workers reads the dimension's page close; here every request has a record of its own,
// not attached to a dimension, whose name carries the key: "k:<seconds from now>", "k:none" (no page), or "k:past" (a
// key earlier than the sort, which the queue must not treat as missing). "stop" makes the key function signal the queue,
// to test a stop request during the sort.

static std::mutex ml_test_records_mutex;
static std::unordered_map<ml_dimension_t *, std::string> ml_test_records;     // with a reference to each

static ml_queue_item_t ml_test_item(enum ml_queue_item_type type, const char *id)
{
    ml_queue_item_t item = {};
    item.type = type;
    item.dim = new ml_dimension_t();
    item.dim->refcount = 2;     // the request's and the one of ml_test_records
    spinlock_init(&item.dim->slock);

    std::lock_guard<std::mutex> lock(ml_test_records_mutex);
    ml_test_records[item.dim] = id;
    return item;
}

static ml_queue_item_t ml_test_create_item(const char *id)
{
    return ml_test_item(ML_QUEUE_ITEM_TYPE_CREATE_NEW_MODEL, id);
}

static std::string ml_test_record_id(ml_dimension_t *dim)
{
    std::lock_guard<std::mutex> lock(ml_test_records_mutex);
    return ml_test_records.at(dim);
}

// What a training thread does with a request it does not requeue.
static std::string ml_test_consume(const ml_queue_item_t &item)
{
    std::string id = ml_test_record_id(item.dim);
    ml_dimension_unref(item.dim);
    return id;
}

static void ml_test_queue_destroy(ml_queue_t *q)
{
    ml_queue_destroy(q);

    bool released = true;
    for (auto &p : ml_test_records) {
        released = released && p.first->refcount == 1;
        ml_dimension_unref(p.first);
    }
    ml_test_records.clear();
    ML_TEST_ASSERT(released, "the queue releases every request it still holds, once");
}

static size_t ml_test_key_calls = 0;

static time_t ml_test_pass_key(ml_dimension_t *dim, void *arg)
{
    ml_test_key_calls++;
    std::string name = ml_test_record_id(dim);
    const char *id = name.c_str();
    time_t now = now_realtime_sec();

    if (!strcmp(id, "stop")) {
        ml_queue_signal(static_cast<ml_queue_t *>(arg));
        return 0;
    }
    if (!strcmp(id, "k:none"))
        return 0;
    if (!strncmp(id, "k:past", 6))
        return now - 50;
    if (!strncmp(id, "k:", 2))
        return now + strtol(id + 2, nullptr, 10);
    return 0;
}

static std::string ml_test_pop_id(ml_queue_t *q, bool *stopped)
{
    ml_queue_item_t item = ml_queue_pop(q);
    if (item.type == ML_QUEUE_ITEM_STOP_REQUEST) {
        *stopped = true;
        return "";
    }
    *stopped = false;
    return ml_test_consume(item);
}

static void test_queue_pass_is_sorted_by_key()
{
    fprintf(stderr, "  test_queue_pass_is_sorted_by_key...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_pass_key, q);

    // push order is deliberately not key order; one entry has no open page
    const char *ids[] = { "k:300", "k:none", "k:100", "k:past", "k:200" };
    for (const char *id : ids)
        ml_queue_push(q, ml_test_create_item(id));

    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == 5, "all pushed entries are counted before the pass starts");

    bool stopped = false;
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:none", "the key-0 entry (no page) is trained first");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:past", "then the key earlier than the sort, in its own place");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:100", "then the earliest page completion");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:200", "then the next page close");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:300", "then the latest page close");
    ML_TEST_ASSERT(!stopped, "no stop request was seen");

    ml_queue_stats_t stats = ml_queue_stats(q);
    ML_TEST_ASSERT(stats.passes_sorted == 1, "exactly one pass was sorted");
    ML_TEST_ASSERT(stats.pass_entries == 5, "the pass had all five entries");
    ML_TEST_ASSERT(stats.pass_key0_entries == 1, "one entry had no open page");
    ML_TEST_ASSERT(stats.total_create_new_model_requests_popped == 5, "five entries were popped");
    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == 0, "the queue is empty after the pass");

    ml_test_queue_destroy(q);
}

static void test_queue_once_per_pass_and_mid_pass_arrivals()
{
    fprintf(stderr, "  test_queue_once_per_pass_and_mid_pass_arrivals...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_pass_key, q);

    ml_queue_push(q, ml_test_create_item("k:30"));
    ml_queue_push(q, ml_test_create_item("k:10"));
    ml_queue_push(q, ml_test_create_item("k:20"));

    bool stopped = false;
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:10", "the first pop sorts the pass and serves the earliest key");

    // arrivals during a pass - a requeue of the entry just trained, and a brand-new dimension with an earlier
    // key than everything still in the pass - belong to the FOLLOWING pass
    ml_queue_push(q, ml_test_create_item("k:10"));
    ml_queue_push(q, ml_test_create_item("k:5"));

    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:20", "the current pass continues in its sorted order");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:30", "the current pass is finished before any arrival");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:5", "the next pass is sorted on its own keys");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:10", "the requeued entry is trained once in the next pass");
    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == 0, "every entry was trained exactly once per pass");

    ml_queue_stats_t stats = ml_queue_stats(q);
    ML_TEST_ASSERT(stats.passes_sorted == 2, "two passes were sorted");
    ML_TEST_ASSERT(stats.pass_entries == 2, "the last pass had the two arrivals");

    ml_test_queue_destroy(q);
}

static void test_queue_without_key_fn_keeps_push_order()
{
    fprintf(stderr, "  test_queue_without_key_fn_keeps_push_order...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_push(q, ml_test_create_item("k:300"));
    ml_queue_push(q, ml_test_create_item("k:100"));
    ml_queue_push(q, ml_test_create_item("k:200"));

    bool stopped = false;
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:300", "without a key function the pass keeps push order (1)");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:100", "without a key function the pass keeps push order (2)");
    ML_TEST_ASSERT(ml_test_pop_id(q, &stopped) == "k:200", "without a key function the pass keeps push order (3)");

    ml_test_queue_destroy(q);
}

static void test_queue_add_model_served_before_create_model()
{
    fprintf(stderr, "  test_queue_add_model_served_before_create_model...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_pass_key, q);

    ml_queue_push(q, ml_test_create_item("k:100"));

    ml_queue_item_t add = ml_test_item(ML_QUEUE_ITEM_TYPE_ADD_EXISTING_MODEL, "streamed");
    add.inlined_km.after = 100;
    add.inlined_km.before = 200;
    ml_queue_push(q, add);

    ml_queue_item_t item = ml_queue_pop(q);
    ML_TEST_ASSERT(item.type == ML_QUEUE_ITEM_TYPE_ADD_EXISTING_MODEL, "add-model requests keep their priority over the pass");
    ML_TEST_ASSERT(item.inlined_km.after == 100 && item.inlined_km.before == 200 && ml_test_consume(item) == "streamed",
                   "the request carries its model and its dimension");
    item = ml_queue_pop(q);
    ML_TEST_ASSERT(item.type == ML_QUEUE_ITEM_TYPE_CREATE_NEW_MODEL && ml_test_consume(item) == "k:100", "then the pass is served");

    ml_test_queue_destroy(q);
}

static void test_queue_stop_during_pass_sort()
{
    fprintf(stderr, "  test_queue_stop_during_pass_sort...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_pass_key, q);

    ml_queue_push(q, ml_test_create_item("k:100"));
    ml_queue_push(q, ml_test_create_item("stop"));
    ml_queue_push(q, ml_test_create_item("k:200"));

    ml_test_key_calls = 0;
    ml_queue_item_t item = ml_queue_pop(q);
    ML_TEST_ASSERT(item.type == ML_QUEUE_ITEM_STOP_REQUEST, "a stop request during the key resolution is honoured");
    ML_TEST_ASSERT(ml_test_key_calls < 3, "the resolution stops at the stop request instead of finishing the pass");
    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == 3, "the entries of the abandoned pass are kept");

    ml_queue_stats_t stats = ml_queue_stats(q);
    ML_TEST_ASSERT(stats.passes_sorted == 0, "an abandoned pass is not counted as sorted");

    ml_test_queue_destroy(q);
}

static void test_queue_stop_at_last_key()
{
    fprintf(stderr, "  test_queue_stop_at_last_key...\n");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_pass_key, q);

    ml_queue_push(q, ml_test_create_item("k:100"));
    ml_queue_push(q, ml_test_create_item("k:200"));
    ml_queue_push(q, ml_test_create_item("stop"));

    ml_queue_item_t item = ml_queue_pop(q);
    ML_TEST_ASSERT(item.type == ML_QUEUE_ITEM_STOP_REQUEST, "a stop request during the last key callback is honoured");
    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == 3, "the entries of the abandoned pass are kept");

    ml_queue_stats_t stats = ml_queue_stats(q);
    ML_TEST_ASSERT(stats.passes_sorted == 0, "a pass whose last key saw the stop request is not sorted");

    ml_test_queue_destroy(q);
}

static void test_queue_sort_pass_orders_by_key()
{
    fprintf(stderr, "  test_queue_sort_pass_orders_by_key...\n");

    std::deque<ml_create_model_entry_t> pass;
    ml_create_model_entry_t e;
    e.dim = nullptr;
    e.key = 1000; pass.push_back(e);
    e.key = 999;  pass.push_back(e);   // an early key is a valid completion time, not an idle page
    e.key = 5000; pass.push_back(e);
    e.key = 0;    pass.push_back(e);
    e.key = 1000; pass.push_back(e);   // equal keys are allowed and stay adjacent

    size_t key0 = 0;
    ml_queue_sort_pass(pass, &key0);

    ML_TEST_ASSERT(key0 == 1, "only the zero key is counted as key 0");
    ML_TEST_ASSERT(pass[0].key == 0, "the key-0 entry sorts first");
    ML_TEST_ASSERT(pass[1].key == 999, "an early key keeps its place instead of becoming key 0");
    ML_TEST_ASSERT(pass[2].key == 1000 && pass[3].key == 1000, "equal keys sort together");
    ML_TEST_ASSERT(pass[4].key == 5000, "later completions sort last");
}

// ---- shared queue: several consumers --------------------------------------------------------------------------
//
// All training threads consume one queue. The key callback below parks the sorter on a gate on its first call, so a
// test knows a pass is being sorted (the queue marks it and releases its mutex) while it starts the other consumers.

struct ml_test_gate {
    std::mutex mutex;
    std::condition_variable cv;
    bool reached = false;
    bool released = false;
};

static time_t ml_test_gated_key(ml_dimension_t *dim, void *arg)
{
    ml_test_gate *gate = static_cast<ml_test_gate *>(arg);
    {
        std::unique_lock<std::mutex> lock(gate->mutex);
        if (!gate->reached) {
            gate->reached = true;
            gate->cv.notify_all();
            gate->cv.wait(lock, [gate] { return gate->released; });
        }
    }
    return now_realtime_sec() + strtol(ml_test_record_id(dim).c_str() + 2, nullptr, 10);
}

static bool ml_test_wait_for(const std::function<bool()> &cond)
{
    // bounded: a broken queue fails an assertion (and the run is aborted) instead of hanging the test run
    for (size_t i = 0; i < 5000; i++) {
        if (cond())
            return true;
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    return false;
}

static size_t ml_test_queue_waiters(ml_queue_t *q)
{
    netdata_mutex_lock(&q->mutex);
    size_t n = q->waiters;
    netdata_mutex_unlock(&q->mutex);
    return n;
}

static void ml_test_join_or_abort(std::vector<std::thread> &threads, bool all_returned, const char *what)
{
    if (!all_returned) {
        // a consumer is stuck in the queue; its thread references this test's locals, so it can be neither joined nor
        // left behind: stop the test run here
        fprintf(stderr, "  FAIL: %s - consumers did not return, aborting the test run\n", what);
        abort();
    }
    for (auto &t : threads)
        t.join();
}

static void test_queue_consumers_share_one_sort()
{
    fprintf(stderr, "  test_queue_consumers_share_one_sort...\n");

    const size_t consumers = 4, entries = 200;
    ml_test_gate gate;
    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_gated_key, &gate);

    for (size_t i = 0; i < entries; i++) {
        char id[32];
        snprintfz(id, sizeof(id), "k:%zu", (i * 7919) % entries);   // pushed out of key order
        ml_queue_push(q, ml_test_create_item(id));
    }

    std::mutex popped_mutex;
    std::vector<std::string> popped;
    std::atomic<size_t> returned{0};
    std::atomic<size_t> sorted_by{0};
    std::atomic<size_t> add_models{0};

    auto consume = [&]() {
        while (true) {
            ml_queue_pass_timing_t timing;
            ml_queue_item_t item = ml_queue_pop(q, &timing);
            if (timing.sorted)
                sorted_by++;
            if (item.type == ML_QUEUE_ITEM_STOP_REQUEST)
                break;
            std::string id = ml_test_consume(item);
            if (item.type == ML_QUEUE_ITEM_TYPE_ADD_EXISTING_MODEL) {
                add_models++;
                continue;
            }
            std::lock_guard<std::mutex> lock(popped_mutex);
            popped.emplace_back(id);
        }
        returned++;
    };

    std::vector<std::thread> threads;
    threads.emplace_back(consume);
    bool sorting = ml_test_wait_for([&] { std::lock_guard<std::mutex> l(gate.mutex); return gate.reached; });
    ML_TEST_ASSERT(sorting, "the first consumer starts sorting the pass");

    for (size_t i = 1; i < consumers; i++)
        threads.emplace_back(consume);
    bool parked = ml_test_wait_for([&] { return ml_test_queue_waiters(q) == consumers - 1; });
    ML_TEST_ASSERT(parked, "consumers arriving during the sort wait instead of sorting again");

    // the sorter is still parked in the key callback: a waiting consumer serves an add-model request meanwhile
    ml_queue_push(q, ml_test_item(ML_QUEUE_ITEM_TYPE_ADD_EXISTING_MODEL, "add"));
    bool served = ml_test_wait_for([&] { return add_models.load() == 1; });
    ML_TEST_ASSERT(served, "an add-model request is served while another consumer sorts the pass");
    bool reparked = ml_test_wait_for([&] { return ml_test_queue_waiters(q) == consumers - 1; });
    ML_TEST_ASSERT(reparked && ml_queue_stats(q).passes_sorted == 0,
                   "after serving it the consumer waits for the pass again, still inside the one sort");

    {
        std::lock_guard<std::mutex> l(gate.mutex);
        gate.released = true;
    }
    gate.cv.notify_all();

    bool drained = ml_test_wait_for([&] { std::lock_guard<std::mutex> l(popped_mutex); return popped.size() == entries; });
    ML_TEST_ASSERT(drained, "the consumers drain the published pass");
    bool idle = ml_test_wait_for([&] { return ml_test_queue_waiters(q) == consumers; });
    ML_TEST_ASSERT(idle, "with the pass drained every consumer waits");

    ml_queue_signal(q);
    bool all_returned = ml_test_wait_for([&] { return returned.load() == consumers; });
    ML_TEST_ASSERT(all_returned, "a stop request wakes every consumer");
    ml_test_join_or_abort(threads, all_returned, "test_queue_consumers_share_one_sort");

    std::set<std::string> unique(popped.begin(), popped.end());
    ML_TEST_ASSERT(popped.size() == entries && unique.size() == entries, "every entry is popped exactly once");
    ML_TEST_ASSERT(ml_queue_stats(q).passes_sorted == 1, "one sort serves every consumer");
    ML_TEST_ASSERT(sorted_by.load() == 1, "only the consumer that sorted reports the pass timing");

    ml_test_queue_destroy(q);
}

static void test_queue_stop_during_sort_wakes_every_consumer()
{
    fprintf(stderr, "  test_queue_stop_during_sort_wakes_every_consumer...\n");

    const size_t consumers = 4, entries = 50;
    ml_test_gate gate;
    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_test_gated_key, &gate);

    for (size_t i = 0; i < entries; i++) {
        char id[32];
        snprintfz(id, sizeof(id), "k:%zu", i);
        ml_queue_push(q, ml_test_create_item(id));
    }

    std::atomic<size_t> stops{0};
    auto consume = [&]() {
        ml_queue_item_t item = ml_queue_pop(q);
        if (item.type == ML_QUEUE_ITEM_STOP_REQUEST)
            stops++;
    };

    std::vector<std::thread> threads;
    threads.emplace_back(consume);
    bool sorting = ml_test_wait_for([&] { std::lock_guard<std::mutex> l(gate.mutex); return gate.reached; });
    ML_TEST_ASSERT(sorting, "the first consumer starts sorting the pass");

    for (size_t i = 1; i < consumers; i++)
        threads.emplace_back(consume);
    bool parked = ml_test_wait_for([&] { return ml_test_queue_waiters(q) == consumers - 1; });
    ML_TEST_ASSERT(parked, "the other consumers wait for the pass");

    ml_queue_signal(q);
    {
        std::lock_guard<std::mutex> l(gate.mutex);
        gate.released = true;
    }
    gate.cv.notify_all();

    bool all_stopped = ml_test_wait_for([&] { return stops.load() == consumers; });
    ML_TEST_ASSERT(all_stopped, "a stop during a sort returns STOP to the sorter and to every waiting consumer");
    ml_test_join_or_abort(threads, all_stopped, "test_queue_stop_during_sort_wakes_every_consumer");

    ML_TEST_ASSERT(ml_queue_size(q).create_new_model == entries, "the entries of the abandoned pass are kept");
    ML_TEST_ASSERT(ml_queue_stats(q).passes_sorted == 0, "an abandoned pass is not counted as sorted");

    ml_test_queue_destroy(q);
}

static void test_dimension_accept_downstream_model()
{
    fprintf(stderr, "  test_dimension_accept_downstream_model...\n");

    ml_dimension_t dim = {};
    spinlock_init(&dim.slock);

    ml_kmeans_inlined_t older;
    older.after = 100;
    older.before = 200;
    ml_kmeans_inlined_t newer;
    newer.after = 150;
    newer.before = 300;

    ML_TEST_ASSERT(ml_dimension_accept_downstream_model(&dim, older), "a first model is accepted");

    dim.km_contexts.emplace_back(newer);
    ML_TEST_ASSERT(!ml_dimension_accept_downstream_model(&dim, newer), "the installed model is refused as a duplicate");
    ML_TEST_ASSERT(!ml_dimension_accept_downstream_model(&dim, older),
                   "a model older than the installed one is refused, whichever order two threads pop them in");

    ml_kmeans_inlined_t newest = newer;
    newest.after = 200;
    newest.before = 400;
    ML_TEST_ASSERT(ml_dimension_accept_downstream_model(&dim, newest), "a newer model is accepted");

    dim.training_in_progress = true;
    ML_TEST_ASSERT(ml_dimension_accept_downstream_model(&dim, newest),
                   "a local training in progress does not block a downstream model");
}

// Regression: training threads share one queue, so a child's model for dimension X can be popped by one thread
// while another trains X. The model used to be refused (and never retried) because the local training wrote into the
// dimension's own buffer; now the downstream model is installed, and the local result is dropped when it is ready.
static void test_downstream_model_during_local_training()
{
    fprintf(stderr, "  test_downstream_model_during_local_training...\n");

    ml_dimension_t dim = {};
    spinlock_init(&dim.slock);
    dim.reset_generation = 7;

    // thread A starts a local training of X (ml_dimension_train_model())
    enum ml_worker_result precheck = ML_WORKER_RESULT_OK;
    ML_TEST_ASSERT(!ml_dimension_train_model_precheck(METRIC_TYPE_VARIABLE, dim.has_received_downstream_model,
                                                      dim.training_in_progress, &precheck),
                   "thread A: X goes to local training");
    dim.training_in_progress = true;
    uint32_t generation_a = dim.reset_generation;

    // thread B pops the child's model for X and installs it (ml_worker_add_existing_model())
    ml_kmeans_inlined_t child;
    child.after = 100;
    child.before = 200;
    ML_TEST_ASSERT(ml_dimension_accept_downstream_model(&dim, child), "thread B: the child's model is accepted mid-training");
    ML_TEST_ASSERT(ml_should_publish_model_update(true, dim.reset_generation, dim.reset_generation, false, nullptr),
                   "thread B: the child's model is installed");
    dim.km_contexts.emplace_back(child);
    dim.has_received_downstream_model = true;
    ML_TEST_ASSERT(dim.training_in_progress, "thread B: the install leaves thread A's training flag alone");

    // thread A's training completes: its install is dropped, and its flag cleared
    ML_TEST_ASSERT(!ml_should_publish_model_update(true, dim.reset_generation, generation_a,
                                                   dim.has_received_downstream_model, &dim.training_in_progress),
                   "thread A: the local model is dropped, X is downstream-supplied now");
    ML_TEST_ASSERT(!dim.training_in_progress, "thread A: the dropped install clears its training flag");

    // X's create-model entry then leaves the queue
    ML_TEST_ASSERT(ml_dimension_train_model_precheck(METRIC_TYPE_VARIABLE, dim.has_received_downstream_model,
                                                     dim.training_in_progress, &precheck) &&
                   precheck == ML_WORKER_RESULT_DOWNSTREAM_MODEL_SUPPLIED && !ml_should_requeue_create_new_model(precheck),
                   "the next pop of X stops local training");
}

static void test_pending_models_keep_install_order()
{
    fprintf(stderr, "  test_pending_models_keep_install_order...\n");

    spinlock_init(&Cfg.pending_models_spinlock);
    Cfg.pending_models.clear();

    // two threads install models of ONE dimension; in production its slock orders the installs, here dim_lock does,
    // and the install sequence number is taken under it. A third thread takes batches meanwhile, as the flushes do.
    const time_t per_thread = 2000;
    SPINLOCK dim_lock;
    spinlock_init(&dim_lock);
    time_t next_seq = 0;
    std::atomic<bool> installing{true};
    std::vector<time_t> written;

    auto install = [&]() {
        for (time_t i = 0; i < per_thread; i++) {
            ml_model_info_t info = {};
            spinlock_lock(&dim_lock);
            info.inlined_kmeans.before = (uint32_t) next_seq++;
            ml_pending_models_add(info);
            spinlock_unlock(&dim_lock);
        }
    };
    auto flush = [&]() {
        std::vector<ml_model_info_t> batch;
        while (installing.load()) {
            ml_pending_models_take(batch);
            for (const auto &m : batch)
                written.push_back(m.inlined_kmeans.before);
        }
    };

    std::thread flusher(flush);
    std::thread a(install), b(install);
    a.join();
    b.join();
    installing = false;
    flusher.join();

    std::vector<ml_model_info_t> batch;
    ml_pending_models_take(batch);
    for (const auto &m : batch)
        written.push_back(m.inlined_kmeans.before);

    bool in_order = written.size() == (size_t)(2 * per_thread);
    for (size_t i = 0; in_order && i < written.size(); i++)
        in_order = written[i] == (time_t)i;
    ML_TEST_ASSERT(in_order, "the batches carry every model of the dimension once, in install order");
    ML_TEST_ASSERT(ml_pending_models_count() == 0, "taking a batch empties the shared list");
}

// ---- host-backed ordering test --------------------------------------------------------------------------------
//
// Drives the real key function (ml_queue_dimension_pass_key(): read how many seconds of data the dimension's current
// tier-0 page still needs) against dbengine-backed charts on a live host. Called from test_dbengine()
// with the dbengine unit-test host, because ML's own test entry point has no RRD tree. Two of the charts store data
// that lags the local clock by 30 and 60 minutes, as a parent's children do when it falls behind: their page closes,
// in their own timestamps, are already in the local past, and they must still be ordered by when their pages fill.

static size_t ml_host_test_failures = 0;
#define ML_HOST_TEST_CHECK(cond, msg) do { \
    if (!(cond)) { fprintf(stderr, " >>> ML host-order: %s (line %d)\n", msg, __LINE__); ml_host_test_failures++; } \
} while (0)

static RRDDIM *ml_host_test_create(RRDHOST *host, const char *name, time_t first_point_s, int update_every)
{
    char id[128];
    snprintfz(id, sizeof(id) - 1, "ml-order-%s-%d", name, (int)getpid());

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if (!rd || rd->tiers[0].seb != STORAGE_ENGINE_BACKEND_DBENGINE || !rd->tiers[0].sch)
        return nullptr;

    storage_engine_store_metric(rd->tiers[0].sch, (usec_t)first_point_s * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);
    return rd;
}

static void ml_host_test_push(ml_queue_t *q, ml_dimension_t *dim)
{
    ml_queue_item_t item = {};
    item.type = ML_QUEUE_ITEM_TYPE_CREATE_NEW_MODEL;
    item.dim = ml_dimension_ref(dim);
    ml_queue_push(q, item);
}

// The test keeps references of its own, so a popped record can be compared after its reference is released.
static ml_dimension_t *ml_host_test_pop(ml_queue_t *q)
{
    ml_queue_item_t item = ml_queue_pop(q);
    if (item.type != ML_QUEUE_ITEM_TYPE_CREATE_NEW_MODEL)
        return nullptr;
    ml_dimension_unref(item.dim);
    return item.dim;
}

static time_t ml_host_test_to_close(RRDDIM *rd)
{
    spinlock_lock(&rd->tiers[0].spinlock);
    time_t to_close = storage_engine_store_page_time_to_close_s(rd->tiers[0].sch);
    spinlock_unlock(&rd->tiers[0].spinlock);
    return to_close;
}

static void ml_host_test_store_next(RRDDIM *rd, time_t *t)
{
    *t += 1;
    storage_engine_store_metric(rd->tiers[0].sch, (usec_t)*t * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);
}

// Store consecutive points (update_every 1) after *t until the open page needs exactly `target` more seconds. A page
// holds at least max_slots / 3 points (341 on 64-bit builds, 170 on 32-bit ones, whose tier-0 pages are half the
// size), so any target below 169 is reached by counting down a fresh page.
static bool ml_host_test_fill_to(RRDDIM *rd, time_t *t, time_t target)
{
    for (size_t i = 0; i < 5000; i++) {
        if (ml_host_test_to_close(rd) == target)
            return true;
        ml_host_test_store_next(rd, t);
    }
    return false;
}

extern "C" int ml_queue_host_order_unittest(RRDHOST *host)
{
    fprintf(stderr, "  ml_queue_host_order_unittest...\n");
    ml_host_test_failures = 0;

    // Each chart is filled until its open page needs a known number of seconds, so the order of page completion is
    // a (20) < b (60) < c (100) < e (140), and the update_every 5 chart d, which needs at least 169 * 5 s, completes
    // last. Filling stores at most 1024 points, so every chart starts far enough back that none is written
    // in the future: a and e end over an hour and over half an hour behind the local clock, b and c a few minutes.
    auto saved_enabled = Cfg.enable_anomaly_detection;
    Cfg.enable_anomaly_detection = 1;
    ml_host_new(host);      // for the charts below to have ML state; ML is not started

    time_t now = now_realtime_sec();
    time_t t_a = now - 4800, t_b = now - 1200, t_c = now - 1200, t_e = now - 3000;
    RRDDIM *rd_a = ml_host_test_create(host, "a", t_a, 1);
    RRDDIM *rd_b = ml_host_test_create(host, "b", t_b, 1);
    RRDDIM *rd_c = ml_host_test_create(host, "c", t_c, 1);
    RRDDIM *rd_d = ml_host_test_create(host, "d", now - 1200, 5);
    RRDDIM *rd_e = ml_host_test_create(host, "e", t_e, 1);    // deleted mid-pass later
    if (!rd_a || !rd_b || !rd_c || !rd_d || !rd_e) {
        fprintf(stderr, " >>> ML host-order: could not create dbengine-backed charts\n");
        return 1;
    }
    ml_dimension_t *dims[] = {
        (ml_dimension_t *) rd_a->ml_dimension, (ml_dimension_t *) rd_b->ml_dimension, (ml_dimension_t *) rd_c->ml_dimension,
        (ml_dimension_t *) rd_d->ml_dimension, (ml_dimension_t *) rd_e->ml_dimension,
    };
    for (ml_dimension_t *dim : dims) {
        if (!dim) {
            fprintf(stderr, " >>> ML host-order: a dimension has no ML state\n");
            return 1;
        }
        ml_dimension_ref(dim);
    }
    ml_dimension_t *a = dims[0], *b = dims[1], *c = dims[2], *d = dims[3], *e = dims[4];

    bool filled = ml_host_test_fill_to(rd_a, &t_a, 20) && ml_host_test_fill_to(rd_b, &t_b, 60) &&
                  ml_host_test_fill_to(rd_c, &t_c, 100) && ml_host_test_fill_to(rd_e, &t_e, 140);
    ML_HOST_TEST_CHECK(filled, "every chart reached its target seconds-to-close");
    ML_HOST_TEST_CHECK(ml_host_test_to_close(rd_d) > 140, "the update_every 5 chart's page fills after chart e's");
    ML_HOST_TEST_CHECK(t_a + 20 < now - 3600 && t_e + 140 < now - 1800 && t_b + 60 < now && t_c + 100 < now,
                       "every chart's page close, in its own timestamps, is in the local past (an hour and half an hour for a and e)");

    // the real key function turns the seconds still needed into a local completion time
    time_t before = now_realtime_sec();
    time_t key_a = ml_queue_dimension_pass_key(a, nullptr);
    time_t after = now_realtime_sec();
    ML_HOST_TEST_CHECK(key_a >= before + 20 && key_a <= after + 20, "ml_queue_dimension_pass_key() returns now + the seconds the page still needs, for a lagging chart too");

    ml_queue_t *q = ml_queue_init();
    ml_queue_set_pass_key_fn(q, ml_queue_dimension_pass_key, nullptr);

    // pass 1: pushed d, c, e, a, b - trained a, b, c, e, d (lagging and current charts, mixed update_every, ordered
    // by when their pages fill)
    ml_host_test_push(q, d);
    ml_host_test_push(q, c);
    ml_host_test_push(q, e);
    ml_host_test_push(q, a);
    ml_host_test_push(q, b);
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == a, "pass 1: the hour-behind chart whose page fills first is trained first");
    // a mid-pass arrival (a requeue of a) belongs to the next pass, whatever its key
    ml_host_test_push(q, a);
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == b, "pass 1: then the next");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == c, "pass 1: then c");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == e, "pass 1: then the half-hour-behind chart e");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == d, "pass 1: the update_every 5 chart fills last and is trained last");
    ml_queue_stats_t stats = ml_queue_stats(q);
    ML_HOST_TEST_CHECK(stats.pass_entries == 5 && stats.pass_key0_entries == 0, "pass 1: five entries, none with key 0 although two charts lag the clock");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == a, "pass 2 (the mid-pass arrival alone): a");

    // phase change: chart a collects until its page fills and flushes, and opens a new one; a fresh page needs at
    // least 169 more seconds, so among a, b, c, e it now fills last (still before d's, which is not part of the
    // following passes)
    for (size_t i = 0; i < 5000 && ml_host_test_to_close(rd_a) >= 0; i++)
        ml_host_test_store_next(rd_a, &t_a);
    ml_host_test_store_next(rd_a, &t_a);
    ML_HOST_TEST_CHECK(ml_host_test_to_close(rd_a) > 140, "chart a's new page fills after chart e's");

    // pass 3: a, b, c, e requeued in the old order - the new key moves a to the end. MID-PASS, chart c is
    // obsoleted and chart e's dimension is deleted outright: both entries keep the place their keys earned at
    // the pass start and are still served (the worker's training step is what fails to acquire them, as today)
    ml_host_test_push(q, a);
    ml_host_test_push(q, b);
    ml_host_test_push(q, c);
    ml_host_test_push(q, e);
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == b, "pass 3: b first, its page now fills first");
    rrdset_is_obsolete___safe_from_collector_thread(rd_c->rrdset);
    rrddim_free(rd_e->rrdset, rd_e);
    rd_e = nullptr;
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == c, "pass 3: c is still served in its sorted place after its chart was obsoleted mid-pass");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == e, "pass 3: e is still served in its sorted place after its dimension was deleted mid-pass");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == a, "pass 3: a last, its key was re-read at the pass start (its page now fills after e's)");

    // pass 4: the deleted dimension gets key 0 and is served (and dropped) first; the obsoleted chart's still has its
    // page, so it keeps its place
    ML_HOST_TEST_CHECK(ml_queue_dimension_pass_key(e, nullptr) == 0, "a deleted dimension gets key 0");
    ml_host_test_push(q, b);
    ml_host_test_push(q, c);
    ml_host_test_push(q, e);
    ml_host_test_push(q, a);
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == e, "pass 4: the deleted dimension first");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == b, "pass 4: then b");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == c, "pass 4: then the obsoleted chart's");
    ML_HOST_TEST_CHECK(ml_host_test_pop(q) == a, "pass 4: then a");
    stats = ml_queue_stats(q);
    ML_HOST_TEST_CHECK(stats.passes_sorted == 4 && stats.pass_key0_entries == 1, "pass 4: one key-0 entry reported for the last pass");
    ML_HOST_TEST_CHECK(ml_queue_size(q).create_new_model == 0, "every entry was trained exactly once per pass");

    ml_queue_destroy(q);

    // Regression: a create-model request popped while its child is disconnected (orphan host) or its chart is
    // obsolete used to be dropped. The dimension keeps create_new_model_queued, so ml_host_start() does not enqueue it
    // again on reconnect and it was never trained again. Such requests are requeued now; only a dimension that is
    // really gone is dropped. (The worker is not used when the dimension cannot be acquired.)
    bool was_orphan = rrdhost_flag_check(host, RRDHOST_FLAG_ORPHAN);
    rrdhost_flag_set(host, RRDHOST_FLAG_ORPHAN);
    enum ml_worker_result res = ml_worker_create_new_model(nullptr, b);
    if (!was_orphan)
        __atomic_and_fetch(&host->flags, (RRDHOST_FLAGS)~RRDHOST_FLAG_ORPHAN, __ATOMIC_RELEASE);
    ML_HOST_TEST_CHECK(res == ML_WORKER_RESULT_DIMENSION_UNAVAILABLE && ml_should_requeue_create_new_model(res),
                       "a dimension of a disconnected child is requeued, not dropped");

    res = ml_worker_create_new_model(nullptr, c);
    ML_HOST_TEST_CHECK(res == ML_WORKER_RESULT_DIMENSION_UNAVAILABLE && ml_should_requeue_create_new_model(res),
                       "a dimension of an obsolete chart is requeued, not dropped");

    res = ml_worker_create_new_model(nullptr, e);
    ML_HOST_TEST_CHECK(res == ML_WORKER_RESULT_NULL_ACQUIRED_DIMENSION && !ml_should_requeue_create_new_model(res),
                       "a deleted dimension is dropped");

    storage_engine_store_flush(rd_a->tiers[0].sch);
    storage_engine_store_flush(rd_b->tiers[0].sch);
    storage_engine_store_flush(rd_c->tiers[0].sch);
    storage_engine_store_flush(rd_d->tiers[0].sch);

    ML_HOST_TEST_CHECK(!e->rd && e->refcount == 1, "nothing but this test holds the record of the deleted dimension");
    for (ml_dimension_t *dim : dims)
        ml_dimension_unref(dim);
    ml_host_delete(host);
    Cfg.enable_anomaly_detection = saved_enabled;

    fprintf(stderr, "  ml_queue_host_order_unittest: %zu failures\n", ml_host_test_failures);
    return ml_host_test_failures ? 1 : 0;
}

// ---- life-cycle tests ------------------------------------------------------------------------------------------
//
// Real training threads (ml_train_main()) work on real charts while the tests remove or stop what they work on. A thread
// is stopped at a known point without a hook in the ML code:
//
//   sorting   the pass key function of the queue parks the sorter before it reads the dimension. It has only the
//             request, so the dimension, the chart and the node can all be freed meanwhile
//   training  the test holds the dimension's slock from a moment it sees training_in_progress, so the training
//             parks when it finishes, before it uses the node, the chart and the dimension for the last time
//
// Every polling wait is bounded.

extern "C" {
#include "daemon/commands.h"
#include "daemon/pipename.h"
void run_maintenace(void);
}

static constexpr time_t ML_LIFE_POINTS = 4 * 3600;      // a training takes milliseconds: enough to be caught running
static constexpr size_t ML_LIFE_WORKERS = 4;
static constexpr usec_t ML_LIFE_TIMEOUT_UT = 20 * USEC_PER_SEC;

static size_t ml_life_failures = 0;
#define ML_LIFE_CHECK(cond, msg) do { \
    if (!(cond)) { fprintf(stderr, " >>> ML life-cycle: FAIL: %s (line %d)\n", msg, __LINE__); ml_life_failures++; } \
} while (0)

static bool ml_life_wait_for(const std::function<bool()> &cond)
{
    usec_t deadline_ut = now_monotonic_usec() + ML_LIFE_TIMEOUT_UT;
    do {
        if (cond())
            return true;
        sleep_usec(100);
    } while (now_monotonic_usec() < deadline_ut);
    return false;
}

// For what the rest of a test depends on: going on without it would use freed memory or release a lock not held.
static void ml_life_require(bool ok, const char *what)
{
    if (!ok) {
        fprintf(stderr, " >>> ML life-cycle: FAIL: %s, aborting the test run\n", what);
        abort();
    }
}

// An operation running on its own thread, so that one that blocks cannot hang the test run.
struct ml_life_op {
    const char *what;
    std::function<void()> fn;
    std::atomic<bool> done{false};
    ND_THREAD *thread = nullptr;

    static void run(void *arg)
    {
        ml_life_op *op = static_cast<ml_life_op *>(arg);
        op->fn();
        op->done = true;
    }

    ml_life_op(const char *what, std::function<void()> fn) : what(what), fn(std::move(fn))
    {
        thread = nd_thread_create("ML_LIFE", NETDATA_THREAD_OPTION_DEFAULT, run, this);
        if (!thread)
            fatal("ML life-cycle: cannot create a thread for: %s", what);
    }

    void wait()
    {
        if (!ml_life_wait_for([this] { return done.load(); })) {
            // the thread references this test's locals: it can be neither joined nor left behind
            fprintf(stderr, " >>> ML life-cycle: FAIL: '%s' did not return, aborting the test run\n", what);
            abort();
        }
        nd_thread_join(thread);
    }
};

static void ml_life_run(const char *what, const std::function<void()> &fn)
{
    ml_life_op op(what, fn);
    op.wait();
}

struct ml_life_chart {
    RRDHOST *host;
    RRDSET *st;
    RRDDIM *rd;
    ml_dimension_t *dim;    // with a reference, see ml_life_chart_release()
    std::string id;
};

enum ml_life_phase { ML_LIFE_SORTING, ML_LIFE_TRAINING };

static const char *ml_life_phase_name(ml_life_phase phase)
{
    return phase == ML_LIFE_SORTING ? "sorting" : "training";
}

static RRDHOST *ml_life_host_create(const char *guid, const char *hostname)
{
    RRDHOST *host = rrdhost_find_or_create(
        hostname, hostname, guid, "linux", "UTC", "UTC", 0, "unittest", "0", 1, ML_LIFE_POINTS, RRD_DB_MODE_ALLOC,
        false, false, NULL, NULL, NULL, false, 0, 0, NULL, false);
    if (!host)
        fatal("ML life-cycle: cannot create host '%s'", hostname);
    rrdhost_pin_release(host);

    ml_host_start(host);
    ML_LIFE_CHECK(host->ml_host && ml_running_load(host), "ML runs on the new node");
    return host;
}

static ml_life_chart ml_life_chart_create(RRDHOST *host, const char *name)
{
    ml_life_chart c;
    c.host = host;
    c.st = rrdset_create(host, "mllife", name, name, "mllife", NULL, "Unit Testing", "a value", "unittest",
                         NULL, 1, 1, RRDSET_TYPE_LINE);
    c.rd = rrddim_add(c.st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    c.dim = reinterpret_cast<ml_dimension_t *>(c.rd->ml_dimension);
    c.id = rrdset_id(c.st);
    if (!c.dim)
        fatal("ML life-cycle: chart '%s' has no ML state", c.id.c_str());
    ml_dimension_ref(c.dim);

    uint32_t noise = 1;
    time_t now = now_realtime_sec();
    for (time_t t = now - ML_LIFE_POINTS + 1; t <= now; t++) {
        noise = noise * 1664525u + 1013904223u;
        storage_engine_store_metric(c.rd->tiers[0].sch, (usec_t) t * USEC_PER_SEC, (NETDATA_DOUBLE)(noise >> 16),
                                    0, 0, 1, 0, SN_DEFAULT_FLAGS);
    }
    return c;
}

static std::atomic<ml_dimension_t *> ml_life_park_sorter_at{nullptr};
static std::atomic<bool> ml_life_sorter_is_parked{false};

static time_t ml_life_pass_key(ml_dimension_t *dim, void *arg)
{
    while (ml_life_park_sorter_at == dim) {
        ml_life_sorter_is_parked = true;
        sleep_usec(100);
    }
    ml_life_sorter_is_parked = false;
    return ml_queue_dimension_pass_key(dim, arg);
}

// Returns with a training thread parked in `phase` on this dimension, which MUST be the only one queued. The caller
// MUST call ml_life_unpark().
static void ml_life_park(const ml_life_chart &c, ml_life_phase phase)
{
    if (phase == ML_LIFE_SORTING) {
        ml_life_park_sorter_at = c.dim;
        ml_life_require(ml_life_wait_for([] { return ml_life_sorter_is_parked.load(); }),
                        "a training thread is parked sorting the dimension");
        return;
    }

    ml_life_require(ml_life_wait_for([&c] {
        spinlock_lock(&c.dim->slock);
        if (c.dim->training_in_progress)
            return true;    // still holding slock
        // a finished training leaves the dimension constant, and constant dimensions are not trained
        c.dim->mt = METRIC_TYPE_VARIABLE;
        spinlock_unlock(&c.dim->slock);
        return false;
    }), "a training thread is parked training the dimension");
}

static void ml_life_unpark(const ml_life_chart &c, ml_life_phase phase)
{
    if (phase == ML_LIFE_SORTING)
        ml_life_park_sorter_at = nullptr;
    else
        spinlock_unlock(&c.dim->slock);
}

static bool ml_life_queue_is_idle()
{
    ml_queue_t *q = Cfg.training_queue;
    netdata_mutex_lock(&q->mutex);
    bool idle = q->create_next.empty() && q->create_current.empty() && !q->create_sorting &&
                q->waiters == ML_LIFE_WORKERS;
    netdata_mutex_unlock(&q->mutex);
    return idle;
}

// A deleted item is counted as referenced until its last reference goes, then as pending until it is freed.
static bool ml_life_deletes_are_done(DICTIONARY *dict)
{
    dictionary_garbage_collect(dict);
    return !dictionary_referenced_items(dict) && !dictionary_pending_deletes(dict);
}

static bool ml_life_chart_is_gone(RRDHOST *host, const std::string &id)
{
    // the name index is a view of the id index: the chart is freed when both have let it go
    return !rrdset_find(host, id.c_str(), true) && ml_life_deletes_are_done(host->rrdset_root_index_name) &&
           ml_life_deletes_are_done(host->rrdset_root_index);
}

// For a chart that is freed: nothing but the test refers to its records any more.
static void ml_life_chart_release(const ml_life_chart &c)
{
    ML_LIFE_CHECK(ml_life_wait_for(ml_life_queue_is_idle), "the dimension leaves the training queue");
    ML_LIFE_CHECK(!c.dim->rd && c.dim->refcount == 1, "the record of the dimension is detached and released");
    ML_LIFE_CHECK(!c.dim->chart->rs && c.dim->chart->refcount == 1, "the record of the chart is detached and released");
    ml_dimension_unref(c.dim);
}

static void ml_life_check_trains_again(const ml_life_chart &c);

static void ml_life_chart_delete(const ml_life_chart &c)
{
    ml_life_run("delete a chart", [&c] { rrdset_free(c.st); });
    ML_LIFE_CHECK(ml_life_wait_for([&c] { return ml_life_chart_is_gone(c.host, c.id); }), "the chart is freed");
    ml_life_chart_release(c);
}

static void ml_life_test_delete_dimension(RRDHOST *host, ml_life_phase phase)
{
    fprintf(stderr, "  delete a dimension while %s...\n", ml_life_phase_name(phase));
    ml_life_chart c = ml_life_chart_create(host, "dimension");

    ml_life_park(c, phase);
    ml_life_run("delete a dimension", [&c] { rrddim_free(c.st, c.rd); });
    ML_LIFE_CHECK(!rrddim_find(c.st, "dim", true), "the deleted dimension cannot be found");
    if (phase == ML_LIFE_SORTING)
        ML_LIFE_CHECK(ml_life_deletes_are_done(c.st->rrddim_root_index) && !c.dim->rd, "a sort does not delay freeing the dimension");
    else
        ML_LIFE_CHECK(dictionary_referenced_items(c.st->rrddim_root_index) == 1 && c.dim->rd == c.rd &&
                      c.rd->ml_dimension == (rrd_ml_dimension_t *) c.dim,
                      "the dimension stays allocated while the thread trains it");
    ml_life_unpark(c, phase);

    ML_LIFE_CHECK(ml_life_wait_for([&c] { return ml_life_deletes_are_done(c.st->rrddim_root_index); }),
                  "the dimension is freed after the thread releases it");
    ML_LIFE_CHECK(ml_life_wait_for(ml_life_queue_is_idle), "the deleted dimension leaves the training queue");

    ml_life_chart_delete(c);
}

// The moment the sorter reads the page of the dimension: the deletion waits for the read, and only for it.
static void ml_life_test_delete_dimension_while_read(RRDHOST *host)
{
    fprintf(stderr, "  delete a dimension while its page is read...\n");
    ml_life_chart c = ml_life_chart_create(host, "read");

    ml_life_park(c, ML_LIFE_SORTING);
    SPINLOCK *tier_spinlock = &c.rd->tiers[0].spinlock;
    spinlock_lock(tier_spinlock);
    ml_life_unpark(c, ML_LIFE_SORTING);
    ml_life_require(ml_life_wait_for([&c] {
        if (!spinlock_trylock(&c.dim->slock))
            return true;
        spinlock_unlock(&c.dim->slock);
        return false;
    }), "the sorter holds the dimension's record while it reads the page");
    {
        ml_life_op del("delete a dimension", [&c] { rrddim_free(c.st, c.rd); });
        sleep_usec(20 * USEC_PER_MS);
        ML_LIFE_CHECK(!del.done && c.dim->rd == c.rd, "the dimension is not freed under the sorter");
        spinlock_unlock(tier_spinlock);
        del.wait();
    }
    ML_LIFE_CHECK(ml_life_wait_for([&c] { return ml_life_deletes_are_done(c.st->rrddim_root_index); }), "the dimension is freed");
    ml_life_chart_delete(c);
}

static void ml_life_test_delete_chart(RRDHOST *host, ml_life_phase phase)
{
    fprintf(stderr, "  delete a chart while %s...\n", ml_life_phase_name(phase));
    ml_life_chart c = ml_life_chart_create(host, "chart");

    ml_life_park(c, phase);
    ml_life_run("delete a chart", [&c] { rrdset_free(c.st); });
    ML_LIFE_CHECK(!rrdset_find(host, c.id.c_str(), true), "the deleted chart cannot be found");
    if (phase == ML_LIFE_SORTING)
        ML_LIFE_CHECK(ml_life_chart_is_gone(host, c.id) && !c.dim->rd && !c.dim->chart->rs, "a sort does not delay freeing the chart");
    else
        ML_LIFE_CHECK(dictionary_referenced_items(host->rrdset_root_index) == 1 && c.dim->rd == c.rd && c.dim->chart->rs == c.st,
                      "the chart and its dimension stay allocated while the thread trains it");
    ml_life_unpark(c, phase);

    ML_LIFE_CHECK(ml_life_wait_for([&c] { return ml_life_chart_is_gone(c.host, c.id); }),
                  "the chart is freed after the thread releases it");
    ml_life_chart_release(c);
}

// The request of a deleted chart must not train a new chart with the same id. (The deleted one is detached, which is what
// refuses it here; the check of the chart found by id covers only a chart replaced during the acquire itself.)
static void ml_life_test_replace_chart(RRDHOST *host)
{
    fprintf(stderr, "  delete a chart and create it again while sorting...\n");
    ml_life_chart c = ml_life_chart_create(host, "replaced");

    ml_life_park(c, ML_LIFE_SORTING);
    ml_life_run("delete a chart", [&c] { rrdset_free(c.st); });
    ml_life_chart again = ml_life_chart_create(host, "replaced");
    ML_LIFE_CHECK(again.id == c.id && again.dim != c.dim, "the new chart has the same id and records of its own");

    enum ml_worker_result res = ml_worker_create_new_model(nullptr, c.dim);
    ML_LIFE_CHECK(res == ML_WORKER_RESULT_NULL_ACQUIRED_DIMENSION, "the request of the deleted chart is dropped");
    ml_life_unpark(c, ML_LIFE_SORTING);
    ML_LIFE_CHECK(ml_life_wait_for([&c] { return __atomic_load_n(&c.dim->refcount, __ATOMIC_ACQUIRE) == 1; }),
                  "the training threads drop it too");

    ml_life_check_trains_again(again);
    ml_life_chart_delete(again);
    ml_life_chart_release(c);
}

// the same through the service that frees obsolete charts: it skips a chart in use and retries
static void ml_life_test_obsolete_chart(RRDHOST *host, ml_life_phase phase)
{
    fprintf(stderr, "  free an obsolete chart while %s...\n", ml_life_phase_name(phase));
    ml_life_chart c = ml_life_chart_create(host, "obsolete");

    time_t saved = rrdset_free_obsolete_time_s;
    rrdset_free_obsolete_time_s = -10;      // no idle time needed

    auto freed = [&c] {
        run_maintenace();
        return ml_life_chart_is_gone(c.host, c.id);
    };

    ml_life_park(c, phase);
    rrdset_is_obsolete___safe_from_collector_thread(c.st);
    ml_life_run("free obsolete charts", run_maintenace);
    if (phase == ML_LIFE_SORTING)
        ML_LIFE_CHECK(ml_life_wait_for(freed), "a sort does not delay freeing an obsolete chart");
    else {
        RRDSET_ACQUIRED *rsa = rrdset_acquire(host, c.id.c_str());
        ML_LIFE_CHECK(rsa && rrdset_acquired_to_rrdset(rsa) == c.st, "an obsolete chart in use is not freed");
        rrdset_acquired_release(rsa);
    }
    ml_life_unpark(c, phase);

    ML_LIFE_CHECK(ml_life_wait_for(freed), "the obsolete chart is freed once the thread releases it");
    ml_life_chart_release(c);

    rrdset_free_obsolete_time_s = saved;
}

// The service deletes the dimensions of an obsolete chart even when the chart itself is in use and stays. Their requests
// must be dropped, not retried until the chart is freed.
static void ml_life_test_obsolete_chart_in_use(RRDHOST *host)
{
    fprintf(stderr, "  delete the dimension of an obsolete chart that is in use...\n");
    ml_life_chart c = ml_life_chart_create(host, "obsolete-in-use");

    time_t saved = rrdset_free_obsolete_time_s;
    rrdset_free_obsolete_time_s = -10;      // no idle time needed

    ml_life_park(c, ML_LIFE_SORTING);
    RRDSET_ACQUIRED *rsa = rrdset_acquire(host, c.id.c_str());
    rrdset_is_obsolete___safe_from_collector_thread(c.st);
    ml_life_run("free obsolete charts", run_maintenace);
    ML_LIFE_CHECK(rrdset_acquired_to_rrdset(rsa) == c.st && c.dim->chart->rs == c.st && !c.dim->rd,
                  "the dimension is deleted and the chart stays");

    enum ml_worker_result res = ml_worker_create_new_model(nullptr, c.dim);
    ML_LIFE_CHECK(res == ML_WORKER_RESULT_NULL_ACQUIRED_DIMENSION, "the request of the deleted dimension is dropped");

    bool was_orphan = rrdhost_flag_check(host, RRDHOST_FLAG_ORPHAN);
    rrdhost_flag_set(host, RRDHOST_FLAG_ORPHAN);
    res = ml_worker_create_new_model(nullptr, c.dim);
    if (!was_orphan)
        __atomic_and_fetch(&host->flags, (RRDHOST_FLAGS)~RRDHOST_FLAG_ORPHAN, __ATOMIC_RELEASE);
    ML_LIFE_CHECK(res == ML_WORKER_RESULT_NULL_ACQUIRED_DIMENSION, "also when the node is disconnected");

    ml_life_unpark(c, ML_LIFE_SORTING);
    ML_LIFE_CHECK(ml_life_wait_for([&c] { return __atomic_load_n(&c.dim->refcount, __ATOMIC_ACQUIRE) == 1; }),
                  "the training threads drop it while the chart stays");

    rrdset_acquired_release(rsa);
    ML_LIFE_CHECK(ml_life_wait_for([&c] {
        run_maintenace();
        return ml_life_chart_is_gone(c.host, c.id);
    }), "the obsolete chart is freed once it is not in use");
    ml_life_chart_release(c);

    rrdset_free_obsolete_time_s = saved;
}

static bool ml_life_is_training(const ml_life_chart &c)
{
    spinlock_lock(&c.dim->slock);
    bool training = c.dim->training_in_progress;
    spinlock_unlock(&c.dim->slock);
    return training;
}

static bool ml_life_is_reset(const ml_life_chart &c)
{
    spinlock_lock(&c.dim->slock);
    bool reset = c.dim->km_contexts.empty() && c.dim->ts == TRAINING_STATUS_UNTRAINED;
    spinlock_unlock(&c.dim->slock);
    return reset;
}

static void ml_life_check_trains_again(const ml_life_chart &c)
{
    ml_life_park(c, ML_LIFE_TRAINING);
    ml_life_unpark(c, ML_LIFE_TRAINING);
    ML_LIFE_CHECK(ml_life_wait_for([&c] {
        spinlock_lock(&c.dim->slock);
        bool trained = !c.dim->km_contexts.empty() && c.dim->ts == TRAINING_STATUS_TRAINED;
        spinlock_unlock(&c.dim->slock);
        return trained;
    }), "a training after the start installs its model");

    size_t queued = 0;
    for (size_t i = 0; i < 1000; i++)
        queued = std::max(queued, ml_queue_size(Cfg.training_queue).create_new_model);
    ML_LIFE_CHECK(queued <= 1, "a stop and a start do not queue the dimension twice");
}

static void ml_life_test_stop_node(RRDHOST *host)
{
    fprintf(stderr, "  stop ML on a node while training, then start it...\n");
    ml_life_chart c = ml_life_chart_create(host, "stop");

    ml_life_park(c, ML_LIFE_TRAINING);
    {
        ml_life_op stop("stop ML on a node", [host] { ml_host_stop(host); });
        ML_LIFE_CHECK(ml_life_wait_for([host] { return !ml_running_load(host); }), "the stop begins during the training");
        ml_life_unpark(c, ML_LIFE_TRAINING);
        stop.wait();
    }
    ML_LIFE_CHECK(ml_life_wait_for([&c] { return !ml_life_is_training(c); }), "the training ends");
    ML_LIFE_CHECK(ml_life_is_reset(c), "the model of a training that a stop overtook is dropped");

    ml_host_start(host);
    ml_life_check_trains_again(c);
    ml_life_chart_delete(c);
}

static void ml_life_test_restart_node(RRDHOST *host)
{
    fprintf(stderr, "  stop and start ML on a node within one training...\n");
    ml_life_chart c = ml_life_chart_create(host, "restart");

    // The stop takes slock, so this training cannot be parked: it runs, and the attempt counts only when the training
    // is seen running after the start. The stop leaves the dimension constant, so it cannot be a later training.
    bool overlapped = false;
    for (size_t i = 0; i < 100 && !overlapped; i++) {
        ml_life_park(c, ML_LIFE_TRAINING);
        ml_life_unpark(c, ML_LIFE_TRAINING);
        ml_host_stop(host);
        ml_host_start(host);
        overlapped = ml_life_is_training(c);
        ML_LIFE_CHECK(ml_life_wait_for([&c] { return !ml_life_is_training(c); }), "the training ends");
        ML_LIFE_CHECK(ml_life_is_reset(c), "the model of a training older than the stop is dropped after the start");
    }
    ML_LIFE_CHECK(overlapped, "a stop and a start complete within one training");
    ML_LIFE_CHECK(ml_running_load(host), "ML runs after the start");

    ml_life_check_trains_again(c);
    ml_life_chart_delete(c);
}

static void ml_life_test_restart_node_while_sorting(RRDHOST *host)
{
    fprintf(stderr, "  stop and start ML on a node while sorting...\n");
    ml_life_chart c = ml_life_chart_create(host, "sort");

    ml_life_park(c, ML_LIFE_SORTING);
    ml_life_run("stop and start ML on a node", [host] { ml_host_stop(host); ml_host_start(host); });
    ml_life_unpark(c, ML_LIFE_SORTING);

    ml_life_check_trains_again(c);
    ml_life_chart_delete(c);
}

// Archiving a node removes its ML state while a chart can still be in use: the chart is freed later.
static void ml_life_test_chart_outlives_ml_host()
{
    fprintf(stderr, "  free a chart after its node lost its ML state...\n");
    RRDHOST *host = ml_life_host_create("a11ce000-0000-4000-8000-0000000000b2", "ml-life-archived");
    ml_life_chart c = ml_life_chart_create(host, "archived");

    ml_host_stop(host);
    ml_host_delete(host);
    ML_LIFE_CHECK(!host->ml_host && c.st->ml_chart, "the chart has ML state, its node has none");
    ml_life_chart_delete(c);
    ml_life_run("free the node", [host] {
        rrd_wrlock();
        rrdhost_free___while_having_rrd_wrlock(host);
        rrd_wrunlock();
    });
}

static std::string ml_life_model_message(const char *guid, const char *chart, const char *dimension, uint32_t before)
{
    ml_kmeans_inlined_t km = {};
    km.after = before - 1000;
    km.before = before;
    km.max_dist = 1;

    BUFFER *wb = buffer_create(0, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_string(wb, "version", "1");
    buffer_json_member_add_string(wb, "machine-guid", guid);
    buffer_json_member_add_string(wb, "chart", chart);
    buffer_json_member_add_string(wb, "dimension", dimension);
    buffer_json_member_add_object(wb, "model");
    ml_kmeans_serialize(&km, wb);
    buffer_json_object_close(wb);
    buffer_json_finalize(wb);
    std::string message = buffer_tostring(wb);
    buffer_free(wb);
    return message;
}

static void ml_life_test_model_from_child(RRDHOST *host)
{
    fprintf(stderr, "  receive a model from a child...\n");
    ml_life_chart c = ml_life_chart_create(host, "child");
    const char *guid = host->machine_guid;
    uint32_t t = (uint32_t) now_realtime_sec();

    ML_LIFE_CHECK(!ml_model_received_from_child(host, ml_life_model_message(guid, c.id.c_str(), "other", t).c_str()),
                  "a model for an unknown dimension is refused");
    ML_LIFE_CHECK(!ml_model_received_from_child(host, ml_life_model_message(guid, "mllife.other", "dim", t).c_str()),
                  "a model for an unknown chart is refused");
    ML_LIFE_CHECK(ml_model_received_from_child(host, ml_life_model_message(guid, c.id.c_str(), "dim", t).c_str()),
                  "a model for a known dimension is accepted");
    ML_LIFE_CHECK(ml_life_wait_for([&c, t] {
        spinlock_lock(&c.dim->slock);
        bool installed = c.dim->has_received_downstream_model && !c.dim->km_contexts.empty() &&
                         c.dim->km_contexts.back().before == t;
        spinlock_unlock(&c.dim->slock);
        return installed;
    }), "a training thread installs it");
    ML_LIFE_CHECK(ml_life_wait_for(ml_life_queue_is_idle), "the dimension is not trained locally any more");

    ml_life_chart_delete(c);
}

static void ml_life_setup()
{
    Cfg.training_window = ML_LIFE_POINTS;
    Cfg.min_training_window = 900;
    Cfg.max_training_vectors = ML_LIFE_POINTS;      // use every sample, for the longest training
    Cfg.max_samples_to_smooth = 3;
    Cfg.train_every = 0;                            // no pacing between trainings
    Cfg.num_models_to_use = 2;
    Cfg.delete_models_older_than = 86400;
    Cfg.diff_n = 1;
    Cfg.lag_n = 5;
    Cfg.max_kmeans_iters = 1000;
    Cfg.flush_models_batch_size = 8;                // there is no ml.db: a flush discards the batch
    Cfg.enable_statistics_charts = false;
    Cfg.random_nums.assign(1, 0);
    Cfg.training_queue = ml_queue_init();
    ml_queue_set_pass_key_fn(Cfg.training_queue, ml_life_pass_key, nullptr);
    spinlock_init(&Cfg.pending_models_spinlock);
    Cfg.num_worker_threads = ML_LIFE_WORKERS;
    Cfg.workers.resize(ML_LIFE_WORKERS);
    Cfg.detection_thread = NULL;
    Cfg.training_stop = false;
    Cfg.enable_anomaly_detection = 1;

    for (size_t i = 0; i < ML_LIFE_WORKERS; i++) {
        ml_worker_t *worker = &Cfg.workers[i];
        worker->id = i;
        worker->training_cns = new calculated_number_t[ML_LIFE_POINTS * (Cfg.lag_n + 1)]();
        worker->scratch_training_cns = new calculated_number_t[ML_LIFE_POINTS * (Cfg.lag_n + 1)]();
        ml_kmeans_init(&worker->training_kmeans);
        netdata_mutex_init(&worker->nd_mutex);
        worker->stream_payload_buffer = buffer_create(0, NULL);
        worker->stream_wb_buffer = buffer_create(0, NULL);
        worker->nd_thread = nd_thread_create("TRAIN", NETDATA_THREAD_OPTION_DEFAULT, ml_train_main, worker);
        if (!worker->nd_thread)
            fatal("ML life-cycle: cannot create a training thread");
    }
}

static void ml_life_teardown()
{
    ml_workers_free();
    Cfg.workers.clear();
    Cfg.pending_models.clear();
    Cfg.random_nums.clear();
    Cfg.enable_anomaly_detection = 0;
}

static void ml_life_host_free(RRDHOST *host)
{
    ml_life_run("free the node", [host] {
        rrd_wrlock();
        rrdhost_free___while_having_rrd_wrlock(host);
        rrd_wrunlock();
    });
}

static int ml_life_result(const char *name)
{
    fprintf(stderr, "ML %s tests: %zu failures\n", name, ml_life_failures);
    return ml_life_failures ? 1 : 0;
}

extern "C" int ml_lifecycle_unittest(void)
{
    fprintf(stderr, "\nML life-cycle tests:\n");
    ml_life_failures = 0;
    ml_life_setup();

    RRDHOST *host = ml_life_host_create("a11ce000-0000-4000-8000-0000000000b1", "ml-life-cycle");
    for (ml_life_phase phase : { ML_LIFE_SORTING, ML_LIFE_TRAINING }) {
        ml_life_test_delete_dimension(host, phase);
        ml_life_test_delete_chart(host, phase);
        ml_life_test_obsolete_chart(host, phase);
    }
    ml_life_test_obsolete_chart_in_use(host);
    ml_life_test_delete_dimension_while_read(host);
    ml_life_test_replace_chart(host);
    ml_life_test_model_from_child(host);
    ml_life_test_chart_outlives_ml_host();
    ml_life_test_stop_node(host);
    ml_life_test_restart_node(host);
    ml_life_test_restart_node_while_sorting(host);

    fprintf(stderr, "  stop the training threads while training...\n");
    ml_life_chart c = ml_life_chart_create(host, "shutdown");
    ml_life_park(c, ML_LIFE_TRAINING);
    {
        ml_life_op stop("stop the training threads", ml_stop_threads);
        ML_LIFE_CHECK(ml_life_wait_for([] { return Cfg.training_stop.load(); }), "the stop begins during the training");
        ml_life_unpark(c, ML_LIFE_TRAINING);
        stop.wait();
    }
    ML_LIFE_CHECK(!ml_life_is_training(c), "no training is left behind");

    // a collector that outlives the training threads can still create dimensions
    size_t queued = ml_queue_size(Cfg.training_queue).create_new_model;
    ml_life_chart late = ml_life_chart_create(host, "late");
    ML_LIFE_CHECK(ml_queue_size(Cfg.training_queue).create_new_model == queued + 1,
                  "a dimension created after the stop is queued harmlessly");
    ML_LIFE_CHECK(ml_model_received_from_child(host, ml_life_model_message(host->machine_guid, late.id.c_str(), "dim",
                                                                           (uint32_t) now_realtime_sec()).c_str()) &&
                  ml_queue_size(Cfg.training_queue).add_exisiting_model == 1,
                  "so is a model received after the stop");

    // the queue goes last, with requests for dimensions that are gone
    ml_life_host_free(host);
    ML_LIFE_CHECK(!c.dim->rd && !late.dim->rd && late.dim->refcount == 3, "the queued requests keep only the records");
    ml_life_teardown();
    for (const ml_life_chart &l : { c, late }) {
        ML_LIFE_CHECK(l.dim->refcount == 1 && l.dim->chart->refcount == 1, "destroying the queue releases the records");
        ml_dimension_unref(l.dim);
    }
    return ml_life_result("life-cycle");
}

// ---- node removal ----------------------------------------------------------------------------------------------

// `netdatacli remove-stale-node`. The node is a vnode whose collector stopped feeding it: pluginsd_vnode_offline()
// clears these two flags and nothing else, so it is offline (removable) but not orphan, and ML still trains it.
static void ml_life_node_goes_stale(RRDHOST *host)
{
    __atomic_and_fetch(&host->flags, (RRDHOST_FLAGS) ~(RRDHOST_FLAG_VIRTUAL_HOST | RRDHOST_FLAG_COLLECTOR_ONLINE),
                       __ATOMIC_RELEASE);
    ML_LIFE_CHECK(!rrdhost_is_online(host) && !rrdhost_flag_check(host, RRDHOST_FLAG_ORPHAN),
                  "a stale vnode is offline and not orphan");
}

static void ml_life_node_remove_by_command(const char *guid)
{
    std::string args(guid);
    char *message = NULL;
    // cmd_t has the two node commands in the opposite order of the command table: this index is remove-stale-node
    execute_command(CMD_MARK_NODE, &args[0], &message);

    static std::string last;    // the command is retried until the node is gone: print what changes
    if (message && last != message) {
        last = message;
        fprintf(stderr, "    remove-stale-node: %s\n", message);
    }
    freez(message);
}

// The orphan cleanup of the service thread, for an ephemeral child that disconnected two hours ago.
static void ml_life_node_goes_orphan(RRDHOST *host)
{
    __atomic_or_fetch(&host->options, RRDHOST_OPTION_EPHEMERAL_HOST, __ATOMIC_RELEASE);
    host->stream.rcv.status.last_disconnected = now_realtime_sec() - 7200;
    __atomic_store_n(&host->health.evloop_iteration, health_evloop_current_iteration() - 11, __ATOMIC_RELAXED);
    rrdhost_flag_set(host, RRDHOST_FLAG_ORPHAN);
}

static void ml_life_test_remove_node(const char *guid, ml_life_phase phase, bool by_command)
{
    fprintf(stderr, "  remove a node by %s while %s...\n",
            by_command ? "remove-stale-node" : "the orphan cleanup", ml_life_phase_name(phase));

    RRDHOST *host = ml_life_host_create(guid, "ml-node-removal");
    ml_life_chart c = ml_life_chart_create(host, "node");
    std::function<void()> remove = run_maintenace;
    if (by_command) {
        remove = [guid] { ml_life_node_remove_by_command(guid); };
        ml_life_node_goes_stale(host);      // before the training starts
    }

    ml_life_park(c, phase);
    if (!by_command)
        ml_life_node_goes_orphan(host);     // ML does not start on orphans: this one was being trained already

    ml_life_run("remove a node", remove);
    if (phase == ML_LIFE_SORTING)
        ML_LIFE_CHECK(!rrdhost_find_by_guid(guid) && !c.dim->rd, "a sort does not delay removing the node");
    else
        ML_LIFE_CHECK(rrdhost_find_by_guid(guid) == host, "a node in use by a training thread is not freed");

    // this is where the training thread would use a node that was freed too early
    ml_life_unpark(c, phase);

    ML_LIFE_CHECK(ml_life_wait_for([&] {
        if (rrdhost_find_by_guid(guid))
            remove();
        return !rrdhost_find_by_guid(guid);
    }), "the node is removed once the thread releases it");
    ml_life_chart_release(c);
}

static void ml_life_take_as_remover(RRDHOST *host)
{
    ml_life_require(ml_life_wait_for([host] { return rw_spinlock_trywrite_lock(&host->metadata_lifetime_lock); }),
                    "a remover can take the node between two uses by ML");
}

// A removal that starts and gives up: meanwhile ML cannot use the node, but it keeps its dimensions queued.
static void ml_life_test_refused_pin(const char *guid)
{
    fprintf(stderr, "  refuse the node to ML during a removal that gives up...\n");
    RRDHOST *host = ml_life_host_create(guid, "ml-node-pin");
    ml_life_chart c = ml_life_chart_create(host, "refused");

    ml_life_take_as_remover(host);
    {
        AcquiredDimension refused(c.dim);
        ML_LIFE_CHECK(!refused.acquired() && refused.unavailable_temporarily() &&
                      strcmp(refused.acquire_failure(), "host is being removed") == 0,
                      "a node being removed is temporarily unavailable, with its own reason");
    }
    // (the worker is not used when the dimension cannot be acquired)
    ml_worker_result res = ml_worker_create_new_model(nullptr, c.dim);
    ML_LIFE_CHECK(res == ML_WORKER_RESULT_DIMENSION_UNAVAILABLE && ml_should_requeue_create_new_model(res),
                  "a dimension of a node being removed is requeued, not dropped");
    rw_spinlock_write_unlock(&host->metadata_lifetime_lock);

    ml_life_park(c, ML_LIFE_TRAINING);
    ml_life_unpark(c, ML_LIFE_TRAINING);

    ml_life_chart_delete(c);
    ml_life_take_as_remover(host);     // ML leaves no pin behind
    rw_spinlock_write_unlock(&host->metadata_lifetime_lock);
    ml_life_host_free(host);
}

// `which`: 0 to 4 for one case, anything else for all of them (a sanitizer ends the process at the first one it stops)
extern "C" int ml_node_removal_unittest(int which)
{
    fprintf(stderr, "\nML node removal tests:\n");
    ml_life_failures = 0;

    // commands run only when the command server is up: give it a pipe of its own, never the one of an installed agent
    char pipedir[] = "/tmp/netdata-ml-unittest-XXXXXX";
    if (!mkdtemp(pipedir)) {
        fprintf(stderr, " >>> ML node removal: FAIL: cannot create a directory for the command pipe\n");
        return 1;
    }
    char pipename[FILENAME_MAX + 1];
    snprintfz(pipename, sizeof(pipename), "%s/netdata.pipe", pipedir);
    setenv("NETDATA_PIPENAME", pipename, 1);
    if (strcmp(daemon_pipename(), pipename) != 0) {
        fprintf(stderr, " >>> ML node removal: FAIL: the command pipe is already set to '%s'\n", daemon_pipename());
        rmdir(pipedir);
        return 1;
    }
    commands_init();    // starts the server
    commands_init();    // enables all the commands

    time_t saved_orphan = rrdhost_cleanup_orphan_to_archive_time_s, saved_ephemeral = rrdhost_free_ephemeral_time_s;
    rrdhost_cleanup_orphan_to_archive_time_s = rrdhost_free_ephemeral_time_s = 3600;
    ml_life_setup();

    static const char *guids[] = {
        "a11ce000-0000-4000-8000-0000000000c1", "a11ce000-0000-4000-8000-0000000000c2",
        "a11ce000-0000-4000-8000-0000000000c3", "a11ce000-0000-4000-8000-0000000000c4",
    };
    for (int i = 0; i < 4; i++) {
        if (which < 0 || which > 4 || which == i)
            ml_life_test_remove_node(guids[i], (i & 1) ? ML_LIFE_TRAINING : ML_LIFE_SORTING, i < 2);
    }
    if (which < 0 || which >= 4)
        ml_life_test_refused_pin("a11ce000-0000-4000-8000-0000000000c5");

    ml_life_run("stop the training threads", ml_stop_threads);
    ml_life_teardown();
    rrdhost_cleanup_orphan_to_archive_time_s = saved_orphan;
    rrdhost_free_ephemeral_time_s = saved_ephemeral;
    commands_exit();
    unlink(pipename);
    rmdir(pipedir);
    return ml_life_result("node removal");
}

extern "C" int ml_unittest()
{
    fprintf(stderr, "\nML unit tests:\n");

    // Initialize minimal global state needed by ml_features_lag
    Cfg.random_nums.clear();
    Cfg.random_nums.reserve(2048);
    for (size_t i = 0; i < 2048; i++)
        Cfg.random_nums.push_back(0);  // all zeros => all samples pass the cutoff check

    tests_run = 0;
    tests_failed = 0;

    test_features_diff();
    test_features_no_diff();
    test_features_smooth();
    test_features_zero_smooth_matches_one();
    test_features_unused_rows_are_zero();
    test_kmeans_scoring();
    test_kmeans_flat_spread_abstains();
    test_kmeans_zero_distance_model_abstains();
    test_full_pipeline();
    test_kmeans_inlined_empty_source_is_zero_initialized();
    test_features_preprocess_below_min_for_kmeans();
    test_dimension_finalize_constant_state();
    test_chart_update_dimension_counts();
    test_chart_stats_add_covers_every_field();
    test_circular_buffer_equivalence();
    test_cns_ring_reset_semantics();
    test_predict_flat_model_abstains();
    test_dimension_anomaly_score_threshold_range();
    test_predict_max_threshold_flags_anomaly();
    test_same_value_uses_newest_sample();
    test_preprocess_predict_equivalence();
    test_constant_input();
    test_parameter_combinations();
    test_kmeans_timestamp_roundtrip();
    test_kmeans_timestamp_rejection();
    test_kmeans_model_times();
    test_downstream_model_short_circuit_and_requeue();
    test_reset_generation_cancels_model_publish();
    test_queue_pass_is_sorted_by_key();
    test_queue_once_per_pass_and_mid_pass_arrivals();
    test_queue_without_key_fn_keeps_push_order();
    test_queue_add_model_served_before_create_model();
    test_queue_stop_during_pass_sort();
    test_queue_stop_at_last_key();
    test_queue_sort_pass_orders_by_key();
    test_queue_consumers_share_one_sort();
    test_queue_stop_during_sort_wakes_every_consumer();
    test_dimension_accept_downstream_model();
    test_downstream_model_during_local_training();
    test_pending_models_keep_install_order();

    fprintf(stderr, "\nML tests: %d run, %d failed\n", tests_run, tests_failed);

    // Cleanup
    Cfg.random_nums.clear();

    return tests_failed == 0 ? 0 : 1;
}
