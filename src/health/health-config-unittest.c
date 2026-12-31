// SPDX-License-Identifier: GPL-3.0-or-later

#include "health_internals.h"
#include "health-config-unittest.h"
#include "web/api/queries/query.h"
#include "web/api/queries/tg-expression.h"
#include "database/sqlite/sqlite_health.h"

// test case structure for db lookup parsing
typedef struct {
    const char *input;                              // lookup string to parse
    bool should_succeed;                            // expected parsing result
    RRDR_TIME_GROUPING expected_group;              // expected grouping method
    ALERT_LOOKUP_TIME_GROUP_CONDITION expected_cond; // expected condition (for countif)
    NETDATA_DOUBLE expected_value;                  // expected value (for countif/percentile)
    int32_t expected_after;                         // expected after duration in seconds
    int32_t expected_before;                        // expected before (0 or offset)
    const char *description;                        // test description
} db_lookup_test_case_t;

// mark value as "don't care" for tests that don't use it.
//
// DC_COND has to be OUTSIDE the enum: it used to be EQUAL, which is also
// the value the parser defaults to, so every row that meant "and the
// condition must come out EQUAL" was silently unchecked.
#define DC_VALUE NAN
#define DC_COND ((ALERT_LOOKUP_TIME_GROUP_CONDITION)0xFF)

static const db_lookup_test_case_t test_cases[] = {
    // =========================================================================
    // STOCK CONFIG PATTERNS - These are all patterns from src/health/health.d/*.conf
    // =========================================================================

    // Basic grouping methods with duration
    { "average -10m", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -600, 0, "basic average" },
    { "sum -1m", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -60, 0, "basic sum" },
    { "max -10m", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -600, 0, "basic max" },
    { "min -5m", true, RRDR_GROUPING_MIN, DC_COND, DC_VALUE, -300, 0, "basic min" },
    { "avg -1m", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "avg alias" },

    // Duration variations
    { "average -5s", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -5, 0, "seconds duration" },
    { "average -1h", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -3600, 0, "hour duration" },
    { "average -30s", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -30, 0, "30 seconds" },
    { "average -2h", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -7200, 0, "2 hours" },
    { "average -20m", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -1200, 0, "20 minutes" },

    // With 'at' offset (before parameter)
    { "max -2h at -15m", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -7200, -900, "with at offset" },
    { "min -10m at -50m", true, RRDR_GROUPING_MIN, DC_COND, DC_VALUE, -600, -3000, "min with offset" },
    { "average -1m at -10s", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, -10, "avg with small offset" },
    { "max -2m at -1m", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -120, -60, "max with offset" },
    { "average -5m at -5m", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -300, -300, "avg with equal offset" },

    // With 'unaligned' option
    { "average -5s unaligned", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -5, 0, "with unaligned" },
    { "sum -1m unaligned", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -60, 0, "sum unaligned" },
    { "max -10s unaligned", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -10, 0, "max unaligned" },

    // With 'absolute' option
    { "average -1m unaligned absolute", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "with absolute" },
    { "sum -10m unaligned absolute", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -600, 0, "sum absolute" },

    // With 'percentage' option
    { "average -1m unaligned percentage", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "with percentage" },

    // With 'of' dimension filter
    { "max -10m every 1m of read_errs", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -600, 0, "with of dimension" },
    { "average -10m unaligned of yellow", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -600, 0, "of single dim" },
    { "average -1m unaligned of anomaly_rate", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "of anomaly_rate" },
    { "average -10m unaligned of user,system,softirq,irq,guest", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -600, 0, "of multiple dims" },
    { "average -1m unaligned absolute of !success,*", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "of negated pattern" },
    { "sum -1m unaligned of success", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -60, 0, "sum of dim" },

    // With 'match-names' option
    { "max -1s unaligned match-names of BT,NG", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -1, 0, "with match-names" },
    { "average -10m unaligned match-names of used", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -600, 0, "avg match-names" },
    { "average -60s unaligned absolute match-names of overwritten", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "absolute match-names" },

    // With 'every' option
    { "max -10m every 1m of read_errs", true, RRDR_GROUPING_MAX, DC_COND, DC_VALUE, -600, 0, "with every" },

    // Complex combinations from stock configs
    { "average -10m unaligned of iowait", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -600, 0, "cpu iowait" },
    { "sum -30m unaligned", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -1800, 0, "ram 30m sum" },
    { "sum -30m unaligned absolute of out", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -1800, 0, "swap out" },
    { "sum -10m unaligned absolute of received", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -600, 0, "net received" },
    { "average -60s unaligned absolute of ListenOverflows", true, RRDR_GROUPING_AVERAGE, DC_COND, DC_VALUE, -60, 0, "tcp listen" },
    { "sum -1m unaligned absolute", true, RRDR_GROUPING_SUM, DC_COND, DC_VALUE, -60, 0, "bcache errors" },

    // =========================================================================
    // PARAMETERIZED AGGREGATION FUNCTIONS
    // =========================================================================

    // countif with comparison operators
    { "countif(>0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.5, -600, 0, "countif greater" },
    { "countif(>=0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 0.5, -600, 0, "countif greater equal" },
    { "countif(<0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, 0.5, -600, 0, "countif less" },
    { "countif(<=0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS_EQUAL, 0.5, -600, 0, "countif less equal" },
    { "countif(!=0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0.5, -600, 0, "countif not equal" },
    { "countif(<>0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0.5, -600, 0, "countif not equal alt" },
    { "countif(0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.5, -600, 0, "countif equal (default)" },
    { "countif(=0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.5, -600, 0, "countif explicit equal" },
    { "countif(:0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.5, -600, 0, "countif colon equal" },
    { "countif(==0.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.5, -600, 0, "countif double equal" },
    { "countif(!5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 5.0, -600, 0, "countif bang not equal" },

    // countif with integer values
    { "countif(>0) -5m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.0, -300, 0, "countif >0" },
    { "countif(>1) -5m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 1.0, -300, 0, "countif >1" },
    { "countif(>100) -5m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 100.0, -300, 0, "countif >100" },

    // countif with decimal starting with dot
    { "countif(>.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.5, -600, 0, "countif >.5" },
    { "countif(<.25) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, 0.25, -600, 0, "countif <.25" },
    { "countif(=.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.5, -600, 0, "countif =.5" },
    { "countif(>=.1) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 0.1, -600, 0, "countif >=.1" },
    { "countif(>-.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, -0.5, -600, 0, "countif >-.5" },
    { "countif(<-.25) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, -0.25, -600, 0, "countif <-.25" },

    // countif with negative numbers
    { "countif(>-3) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, -3.0, -600, 0, "countif >-3" },
    { "countif(>=-3) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, -3.0, -600, 0, "countif >=-3" },
    { "countif(<-1.5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, -1.5, -600, 0, "countif <-1.5" },
    { "countif(=-10) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, -10.0, -600, 0, "countif =-10" },

    // countif with explicit positive sign
    { "countif(>+5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5.0, -600, 0, "countif >+5" },
    { "countif(=+0) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.0, -600, 0, "countif =+0" },

    // countif with scientific notation
    { "countif(>1e-5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 1e-5, -600, 0, "countif scientific" },
    { "countif(<1.5e3) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, 1500.0, -600, 0, "countif sci positive exp" },
    { "countif(>=1E-10) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 1e-10, -600, 0, "countif sci uppercase E" },

    // countif with empty parentheses (defaults to =0)
    { "countif() -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.0, -600, 0, "countif default" },

    // countif with whitespace inside parentheses
    { "countif( >5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5.0, -600, 0, "countif space before op" },
    { "countif(> 5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5.0, -600, 0, "countif space after op" },
    { "countif( > 5 ) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5.0, -600, 0, "countif spaces around" },
    { "countif(  >=  0.5  ) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 0.5, -600, 0, "countif multi spaces" },

    // countif with options
    { "countif(>2.00) -10m unaligned of *", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 2.0, -600, 0, "countif with opts" },
    { "countif(>0) -1m unaligned absolute", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.0, -60, 0, "countif absolute" },

    // percentile variations
    { "percentile( 95 ) -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 95.0, -600, 0, "percentile with spaces" },
    { "percentile(95) -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 95.0, -600, 0, "percentile 95" },
    { "percentile() -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 95, -600, 0, "percentile empty keeps default" },
    { "percentile(>) -10m", true, RRDR_GROUPING_PERCENTILE, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 95, -600, 0, "percentile operator-only keeps default" },
    { "percentile(0) -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 0, -600, 0, "percentile explicit zero" },
    { "percentile(99) -5m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 99.0, -300, 0, "percentile 99" },
    { "percentile(50) -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 50.0, -600, 0, "percentile 50 (median)" },
    { "percentile(75) -1h", true, RRDR_GROUPING_PERCENTILE, DC_COND, 75.0, -3600, 0, "percentile 75" },
    { "percentile(90) -10m unaligned", true, RRDR_GROUPING_PERCENTILE, DC_COND, 90.0, -600, 0, "percentile unaligned" },

    // percentile short forms (predefined)
    { "percentile25 -10m", true, RRDR_GROUPING_PERCENTILE25, DC_COND, DC_VALUE, -600, 0, "percentile25" },
    { "percentile50 -10m", true, RRDR_GROUPING_PERCENTILE50, DC_COND, DC_VALUE, -600, 0, "percentile50" },
    { "percentile75 -10m", true, RRDR_GROUPING_PERCENTILE75, DC_COND, DC_VALUE, -600, 0, "percentile75" },
    { "percentile90 -10m", true, RRDR_GROUPING_PERCENTILE90, DC_COND, DC_VALUE, -600, 0, "percentile90" },
    { "percentile95 -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, DC_VALUE, -600, 0, "percentile95" },
    { "percentile97 -10m", true, RRDR_GROUPING_PERCENTILE97, DC_COND, DC_VALUE, -600, 0, "percentile97" },
    { "percentile98 -10m", true, RRDR_GROUPING_PERCENTILE98, DC_COND, DC_VALUE, -600, 0, "percentile98" },
    { "percentile99 -10m", true, RRDR_GROUPING_PERCENTILE99, DC_COND, DC_VALUE, -600, 0, "percentile99" },

    // trimmed-mean variations
    { "trimmed-mean(5) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 5.0, -600, 0, "trimmed-mean 5%" },
    { "trimmed-mean() -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 5, -600, 0, "trimmed-mean empty keeps default" },
    { "trimmed-mean(>) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5, -600, 0, "trimmed-mean operator-only keeps default" },
    { "trimmed-mean(0) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 0, -600, 0, "trimmed-mean explicit zero" },
    { "trimmed-mean(10) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 10.0, -600, 0, "trimmed-mean 10%" },
    { "trimmed-mean(1.00) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 1.0, -600, 0, "trimmed-mean 1%" },

    // trimmed-mean short forms (predefined)
    { "trimmed-mean1 -10m", true, RRDR_GROUPING_TRIMMED_MEAN1, DC_COND, DC_VALUE, -600, 0, "trimmed-mean1" },
    { "trimmed-mean2 -10m", true, RRDR_GROUPING_TRIMMED_MEAN2, DC_COND, DC_VALUE, -600, 0, "trimmed-mean2" },
    { "trimmed-mean3 -10m", true, RRDR_GROUPING_TRIMMED_MEAN3, DC_COND, DC_VALUE, -600, 0, "trimmed-mean3" },
    { "trimmed-mean5 -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, DC_VALUE, -600, 0, "trimmed-mean5" },
    { "trimmed-mean10 -10m", true, RRDR_GROUPING_TRIMMED_MEAN10, DC_COND, DC_VALUE, -600, 0, "trimmed-mean10" },
    { "trimmed-mean15 -10m", true, RRDR_GROUPING_TRIMMED_MEAN15, DC_COND, DC_VALUE, -600, 0, "trimmed-mean15" },
    { "trimmed-mean20 -10m", true, RRDR_GROUPING_TRIMMED_MEAN20, DC_COND, DC_VALUE, -600, 0, "trimmed-mean20" },
    { "trimmed-mean25 -10m", true, RRDR_GROUPING_TRIMMED_MEAN25, DC_COND, DC_VALUE, -600, 0, "trimmed-mean25" },

    // trimmed-mean with value in parentheses followed by N
    { "trimmed-mean5(1.00) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, DC_COND, 1.0, -600, 0, "trimmed-mean5 with value" },

    // trimmed-median variations
    { "trimmed-median(5) -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN, DC_COND, 5.0, -600, 0, "trimmed-median 5%" },
    { "trimmed-median() -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN, DC_COND, 5, -600, 0, "trimmed-median empty keeps default" },
    { "trimmed-median(>) -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5, -600, 0, "trimmed-median operator-only keeps default" },
    { "trimmed-median(0) -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN, DC_COND, 0, -600, 0, "trimmed-median explicit zero" },
    { "trimmed-median1 -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN1, DC_COND, DC_VALUE, -600, 0, "trimmed-median1" },
    { "trimmed-median5 -10m", true, RRDR_GROUPING_TRIMMED_MEDIAN, DC_COND, DC_VALUE, -600, 0, "trimmed-median5" },

    // median
    { "median -10m", true, RRDR_GROUPING_MEDIAN, DC_COND, DC_VALUE, -600, 0, "median" },
    { "median -5m unaligned", true, RRDR_GROUPING_MEDIAN, DC_COND, DC_VALUE, -300, 0, "median unaligned" },

    // stddev
    { "stddev -10m", true, RRDR_GROUPING_STDDEV, DC_COND, DC_VALUE, -600, 0, "stddev" },
    { "stddev -5m unaligned", true, RRDR_GROUPING_STDDEV, DC_COND, DC_VALUE, -300, 0, "stddev unaligned" },

    // cv (coefficient of variation)
    { "cv -10m", true, RRDR_GROUPING_CV, DC_COND, DC_VALUE, -600, 0, "cv" },

    // ses (single exponential smoothing)
    { "ses -10m", true, RRDR_GROUPING_SES, DC_COND, DC_VALUE, -600, 0, "ses" },
    { "ema -10m", true, RRDR_GROUPING_SES, DC_COND, DC_VALUE, -600, 0, "ema alias" },

    // des (double exponential smoothing)
    { "des -10m", true, RRDR_GROUPING_DES, DC_COND, DC_VALUE, -600, 0, "des" },

    // incremental-sum
    { "incremental-sum -10m", true, RRDR_GROUPING_INCREMENTAL_SUM, DC_COND, DC_VALUE, -600, 0, "incremental-sum" },

    // extremes
    { "extremes -10m", true, RRDR_GROUPING_EXTREMES, DC_COND, DC_VALUE, -600, 0, "extremes" },

    // =========================================================================
    // ERROR CASES
    // =========================================================================

    // Missing duration
    { "average", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "missing duration" },
    { "sum", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "sum missing duration" },
    { "percentile(95)", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "percentile missing duration" },
    { "countif(>0.5)", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "countif missing duration" },

    // Invalid grouping method
    { "invalid -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "invalid method" },
    { "foo -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "unknown method" },

    // Invalid characters in group options
    { "countif(>abc) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "invalid char in countif" },
    { "percentile(abc) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "invalid char in percentile" },

    // Malformed numeric values (lone dot, sign+dot without digits)
    { "countif(.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "lone dot invalid" },
    { "countif(+.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "plus dot invalid" },
    { "countif(-.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "minus dot invalid" },
    { "countif(>.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "greater dot invalid" },
    { "countif(<.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "less dot invalid" },
    { "countif(>=.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "greater-equal dot invalid" },
    { "countif(<=.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "less-equal dot invalid" },
    { "countif(>+.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "greater plus dot invalid" },
    { "countif(<-.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "less minus dot invalid" },
    { "percentile(.) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "percentile lone dot invalid" },

    // Invalid operator combinations
    { "countif(===5) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "triple equals invalid" },
    { "countif(>==5) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "greater double equals invalid" },
    { "countif(<==5) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "less double equals invalid" },
    { "countif(>::5) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "colon after greater invalid" },
    { "countif(>=:5) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "colon after greater-equal invalid" },
    // `<:`/`>:` are inclusive, the same as `<=`/`>=`: the query API has
    // always read them that way and health now shares that grammar
    { "countif(<:5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS_EQUAL, 5.0, -600, 0, "colon after less" },
    { "countif(>:5) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 5.0, -600, 0, "colon after greater" },

    // the shared grammar: gap tokens and the predecessor keywords
    { "percentage-of-time(==gap) -10m", true, RRDR_GROUPING_PERCENTAGE_OF_TIME, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, DC_VALUE, -600, 0, "percentage-of-time equals gap" },
    { "percentage-of-time(!=nan) -10m", true, RRDR_GROUPING_PERCENTAGE_OF_TIME, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, DC_VALUE, -600, 0, "percentage-of-time not nan" },
    { "number-of-times(<previous) -10m", true, RRDR_GROUPING_NUMBER_OF_TIMES, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, DC_VALUE, -600, 0, "number-of-times less than previous" },
    { "number-of-times(<last) -10m", true, RRDR_GROUPING_NUMBER_OF_TIMES, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, DC_VALUE, -600, 0, "number-of-times less than last" },
    { "number-of-flaps(>=10) -10m", true, RRDR_GROUPING_NUMBER_OF_FLAPS, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 10.0, -600, 0, "number-of-flaps threshold" },
    { "percentage-of-samples(>0) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.0, -600, 0, "percentage-of-samples canonical name" },
    { "percentage-of-time(==bogus) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "unknown word operand invalid" },

    // whitespace inside the parentheses is not part of the condition: it is
    // trimmed off both ends before the condition is stored, so writing it
    // out spaced cannot make a different alert out of the same rule
    { "countif( >5 ) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 5.0, -600, 0, "spaced condition" },
    { "percentage-of-time( ==gap ) -10m", true, RRDR_GROUPING_PERCENTAGE_OF_TIME, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, DC_VALUE, -600, 0, "spaced gap token" },

    // the condition grammar belongs to the four condition groupings ONLY.
    // A numeric grouping takes a number, so a WORD operand there is a
    // mistake - accepting it would turn percentile(gap) into percentile 95
    // and average(previous) into a plain average, silently.
    { "percentile(95) -10m", true, RRDR_GROUPING_PERCENTILE, DC_COND, 95, -600, 0, "percentile still takes its number" },
    { "percentile(gap) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "percentile rejects a gap token" },
    { "percentile(previous) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "percentile rejects the predecessor" },
    { "trimmed-mean(gap) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "trimmed-mean rejects a gap token" },
    { "average(previous) -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "average rejects the predecessor" },

    // an operator in FRONT of the number is a different case: it means
    // nothing to these groupings and this parser has always dropped it, so
    // `percentile(>95)` has always run as percentile 95. Refusing it now
    // would disable alerts that work today, so it is accepted and logged.
    // and the condition it wrote is still recorded, exactly as upstream
    // recorded it: it is hashed into the alert's identity, so dropping it
    // would hand every such alert a new config hash on upgrade
    { "percentile(>95) -10m", true, RRDR_GROUPING_PERCENTILE, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 95, -600, 0, "percentile ignores an operator, keeps the number" },
    { "trimmed-mean(>=10) -10m", true, RRDR_GROUPING_TRIMMED_MEAN, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 10, -600, 0, "trimmed-mean ignores an operator, keeps the number" },

    // an empty condition compares equal to zero, the way countif always
    // has. It MUST NOT fall through to the unset legacy value: formatting
    // that produces "nan", which the grammar reads as a GAP token, so the
    // alert would silently become "the share of time with no data"
    { "percentage-of-time() -10m", true, RRDR_GROUPING_PERCENTAGE_OF_TIME, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0, -600, 0, "empty condition compares equal to zero" },
    { "number-of-flaps() -10m", true, RRDR_GROUPING_NUMBER_OF_FLAPS, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0, -600, 0, "empty flaps condition compares equal to zero" },
    { "number-of-times() -10m", true, RRDR_GROUPING_NUMBER_OF_TIMES, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0, -600, 0, "empty times condition compares equal to zero" },

    // Operators with no value (should default to 0)
    { "countif(=) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.0, -600, 0, "equals no value" },
    { "countif(==) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.0, -600, 0, "double equals no value" },
    { "countif(:) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, 0.0, -600, 0, "colon no value" },
    { "countif(>) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0.0, -600, 0, "greater no value" },
    { "countif(<) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, 0.0, -600, 0, "less no value" },
    { "countif(!) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0.0, -600, 0, "bang no value" },
    { "countif(!=) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0.0, -600, 0, "not-equal no value" },
    { "countif(<>) -10m", true, RRDR_GROUPING_COUNTIF, ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0.0, -600, 0, "less-greater no value" },

    // Missing closing parenthesis
    { "countif(>0.5 -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "missing close paren" },
    { "percentile(95 -10m", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "percentile missing paren" },

    // Invalid duration
    { "average -xyz", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "invalid duration" },
    { "average abc", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "non-numeric duration" },

    // Empty input
    { "", false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, "empty input" },

    // Sentinel
    { NULL, false, RRDR_GROUPING_UNDEFINED, DC_COND, DC_VALUE, 0, 0, NULL }
};

static int run_db_lookup_test(const db_lookup_test_case_t *test) {
    // create a copy of the input since parsing modifies the string
    char buffer[1024];
    strncpyz(buffer, test->input, sizeof(buffer) - 1);

    struct rrd_alert_config ac = { 0 };
    ac.time_group_value = NAN;

    int result = health_parse_db_lookup(1, "unittest", buffer, &ac);
    bool succeeded = (result != 0);

    // every exit frees what the parser allocated, so a run under a leak
    // checker reports only real leaks
    #define run_db_lookup_test_return(rc) do {                              \
        string_freez(ac.dimensions);                                        \
        string_freez(ac.time_group_options);                                \
        return (rc);                                                        \
    } while(0)

    // check if success/failure matches expectation
    if(succeeded != test->should_succeed) {
        fprintf(stderr, "FAILED [%s]: expected %s but got %s\n",
                test->description,
                test->should_succeed ? "success" : "failure",
                succeeded ? "success" : "failure");
        run_db_lookup_test_return(1);
    }

    // if test should fail, we're done
    if(!test->should_succeed)
        run_db_lookup_test_return(0);

    int errors = 0;

    // verify grouping method
    if(ac.time_group != test->expected_group) {
        fprintf(stderr, "FAILED [%s]: expected group %u but got %u\n",
                test->description, (unsigned)test->expected_group, (unsigned)ac.time_group);
        errors++;
    }

    // verify after duration
    if(ac.after != test->expected_after) {
        fprintf(stderr, "FAILED [%s]: expected after %d but got %d\n",
                test->description, test->expected_after, ac.after);
        errors++;
    }

    // verify before (offset) if specified
    if(test->expected_before != 0 && ac.before != test->expected_before) {
        fprintf(stderr, "FAILED [%s]: expected before %d but got %d\n",
                test->description, test->expected_before, ac.before);
        errors++;
    }

    // verify condition for countif
    if(test->expected_cond != DC_COND && ac.time_group_condition != test->expected_cond) {
        fprintf(stderr, "FAILED [%s]: expected condition %d but got %d\n",
                test->description, test->expected_cond, ac.time_group_condition);
        errors++;
    }

    // verify value for countif/percentile/trimmed-mean if specified
    if(!isnan(test->expected_value)) {
        if(isnan(ac.time_group_value) || fabsl(ac.time_group_value - test->expected_value) > 0.0001) {
            fprintf(stderr, "FAILED [%s]: expected value %f but got %f\n",
                    test->description, test->expected_value, ac.time_group_value);
            errors++;
        }
    }

    run_db_lookup_test_return(errors);
    #undef run_db_lookup_test_return
}

static int test_db_lookup_frequency_boundaries(int *passed) {
    static const struct {
        int after;
        const char *every;
        bool expected_result;
        int expected_every;
        const char *description;
    } tests[] = {
        { INT_MIN, NULL, true, INT_MIN < -INT_MAX ? 0 : INT_MAX, "minimum after uses a representable frequency" },
        { INT_MIN, "1s", true, 1, "minimum after accepts an explicit frequency" },
        { INT_MIN + 1, NULL, true, -(INT_MIN + 1), "adjacent minimum after keeps its magnitude" },
        { -600, "-1s", false, 600, "negative frequency preserves the derived default" },
        { -600, "0s", true, 0, "zero frequency remains the missing-frequency sentinel" },
        { -600, "1s", true, 1, "minimum positive frequency is accepted" },
        { -600, "10s", true, 10, "ordinary positive frequency is accepted" },
        { -1, NULL, true, 1, "ordinary negative after keeps its magnitude" },
        { INT_MAX, NULL, true, INT_MAX, "maximum after keeps its magnitude" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        char buffer[128];
        snprintfz(buffer, sizeof(buffer), "average %ds%s%s",
                  tests[i].after, tests[i].every ? " every " : "", tests[i].every ? tests[i].every : "");

        struct rrd_alert_config ac = { 0 };
        ac.time_group_value = NAN;

        int result = health_parse_db_lookup(1, "unittest", buffer, &ac);
        if((bool)result != tests[i].expected_result || ac.after != tests[i].after ||
           ac.update_every != tests[i].expected_every) {
            fprintf(stderr,
                    "FAILED [%s]: result=%d after=%d update_every=%d\n",
                    tests[i].description, result, ac.after, ac.update_every);
            failed++;
        }
        else
            (*passed)++;

        string_freez(ac.dimensions);
        string_freez(ac.time_group_options);
    }

    return failed;
}

// The condition is STORED as written, and the alert's configuration hash is
// computed over it, so the same rule spaced differently must not become a
// different alert. Whitespace inside the parentheses is trimmed off both
// ends; everything between the operator and the operand is the condition.
static int test_db_lookup_condition_is_trimmed(int *passed) {
    static const struct {
        const char *input;
        const char *expected_options;
        const char *description;
    } tests[] = {
        { "countif( >5 ) -10m", ">5", "spaces on both sides" },
        { "countif(>5) -10m", ">5", "no spaces at all" },
        { "countif(\t>5\t) -10m", ">5", "tabs on both sides" },
        { "percentage-of-time( ==gap ) -10m", "==gap", "a spaced gap token" },
        { "number-of-times( <previous ) -10m", "<previous", "a spaced predecessor" },
        { "countif(> 5) -10m", "> 5", "the space INSIDE the condition is kept" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        char buffer[128];
        strncpyz(buffer, tests[i].input, sizeof(buffer) - 1);

        struct rrd_alert_config ac = { 0 };
        ac.time_group_value = NAN;

        const char *got = NULL;
        if(!health_parse_db_lookup(1, "unittest", buffer, &ac))
            fprintf(stderr, "FAILED [%s]: '%s' did not parse\n", tests[i].description, tests[i].input);

        else if(!(got = ac.time_group_options ? string2str(ac.time_group_options) : NULL) ||
                strcmp(got, tests[i].expected_options) != 0)
            fprintf(stderr, "FAILED [%s]: stored condition '%s', want '%s'\n",
                    tests[i].description, got ? got : "(none)", tests[i].expected_options);

        else {
            (*passed)++;
            string_freez(ac.dimensions);
            string_freez(ac.time_group_options);
            continue;
        }

        failed++;
        string_freez(ac.dimensions);
        string_freez(ac.time_group_options);
    }

    return failed;
}

// A condition the parser cannot read must leave the DEFAULT behind, never
// the part of itself it managed to read. All public callers reject it, and
// keeping a half-read `>=gap junk` would still be unsafe for an internal
// caller that uses the parser defensively.
static int test_expression_rejects_leave_the_default(int *passed) {
    static const struct {
        const char *condition;
        bool valid;
        const char *description;
    } tests[] = {
        { ">=gap junk", false, "a gap token followed by junk" },
        { "<previous and >5", false, "there are no and/or compounds" },
        { ">5 5", false, "a number followed by junk" },
        { ">nonsense", false, "a word that is not an operand" },
        { ".", false, "a lone dot is not a number" },
        { ">=gap", true, "the same condition without the junk (control)" },
        { "!:5", true, "the colon spellings countif has always accepted" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        TG_EXPRESSION e = {
            .cmp = TG_EXPRESSION_GREATER,
            .operand = TG_EXPRESSION_OPERAND_PREVIOUS,
            .target = 123.0,
            .has_previous = true,
        };
        bool ok = tg_expression_parse(&e, tests[i].condition);

        if(ok != tests[i].valid) {
            fprintf(stderr, "FAILED [%s]: '%s' parsed=%s, want %s\n",
                    tests[i].description, tests[i].condition,
                    ok ? "true" : "false", tests[i].valid ? "true" : "false");
            failed++;
            continue;
        }

        if(!ok && (e.cmp != TG_EXPRESSION_EQUAL ||
                   e.operand != TG_EXPRESSION_OPERAND_NUMBER ||
                   e.target != 0.0 ||
                   tg_expression_wants_gaps(&e))) {
            fprintf(stderr, "FAILED [%s]: rejected '%s' left cmp=%d operand=%d target=%f behind, want the ==0 default\n",
                    tests[i].description, tests[i].condition,
                    (int)e.cmp, (int)e.operand, (double)e.target);
            failed++;
            continue;
        }

        (*passed)++;
    }

    return failed;
}

// Missing expression text is the historical ==0 default. When the operator
// is present but its operand is omitted, the operator itself is preserved and
// still compares against numeric zero.
static int test_expression_omitted_operand_defaults_to_zero(int *passed) {
    static const struct {
        const char *condition;
        TG_EXPRESSION_CMP expected_cmp;
        const char *description;
    } tests[] = {
        { NULL, TG_EXPRESSION_EQUAL, "an absent condition" },
        { "", TG_EXPRESSION_EQUAL, "an empty condition" },
        { "   ", TG_EXPRESSION_EQUAL, "a whitespace-only condition" },
        { ">", TG_EXPRESSION_GREATER, "greater than with no operand" },
        { "<=   ", TG_EXPRESSION_LESSEQUAL, "less-or-equal with no operand" },
        { "!", TG_EXPRESSION_NOTEQUAL, "not-equal with no operand" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        TG_EXPRESSION e = {
            .cmp = TG_EXPRESSION_GREATER,
            .operand = TG_EXPRESSION_OPERAND_PREVIOUS,
            .target = 123.0,
            .has_previous = true,
        };
        bool ok = tg_expression_parse(&e, tests[i].condition);

        if(!ok || e.cmp != tests[i].expected_cmp ||
           e.operand != TG_EXPRESSION_OPERAND_NUMBER || e.target != 0.0 ||
           tg_expression_wants_gaps(&e)) {
            fprintf(stderr,
                    "FAILED [%s]: parsed=%s cmp=%d operand=%d target=%f wants_gaps=%s\n",
                    tests[i].description, ok ? "true" : "false", (int)e.cmp,
                    (int)e.operand, (double)e.target,
                    tg_expression_wants_gaps(&e) ? "true" : "false");
            failed++;
        }
        else
            (*passed)++;
    }

    return failed;
}

static int test_expression_mixed_count_previous(int *passed) {
    static const struct {
        const char *condition;
        const char *description;
        size_t points;
        struct {
            TG_POINT point;
            NETDATA_DOUBLE share;
        } steps[7];
    } tests[] = {
        { "<previous", "singleton retains the preceding window bound", 4, {
            { { .value=55, .sum=110, .min=10, .max=100, .count=2, .first=true }, 0 },
            { { .value=75, .sum=75, .min=75, .max=75, .count=1, .first=true }, 1 },
            { { .value=73, .sum=75, .min=75, .max=75, .count=1, .first=false }, 1 },
            { { .value=80, .sum=80, .min=80, .max=80, .count=1, .first=true }, 0 },
        } },
        { "<previous", "singleton does not recount the preceding reset", 7, {
            { { .value=100, .sum=200, .min=100, .max=100, .count=2, .first=true }, 0 },
            { { .value=40, .sum=120, .min=0, .max=110, .count=3, .first=true }, 1 },
            { { .value=NAN, .sum=NAN, .min=NAN, .max=NAN, .count=1, .is_gap=true, .first=true }, 0 },
            { { .value=20, .sum=20, .min=20, .max=20, .count=1, .first=true }, 0 },
            { { .value=5, .sum=20, .min=20, .max=20, .count=1, .first=false }, 0 },
            { { .value=25, .sum=25, .min=25, .max=25, .count=1, .first=true }, 0 },
            { { .value=5, .sum=5, .min=5, .max=5, .count=1, .first=true }, 1 },
        } },
        { "<previous", "ordinary samples retain exact predecessor comparisons", 3, {
            { { .value=100, .sum=100, .min=100, .max=100, .count=1, .first=true }, 0 },
            { { .value=50, .sum=50, .min=50, .max=50, .count=1, .first=true }, 1 },
            { { .value=60, .sum=60, .min=60, .max=60, .count=1, .first=true }, 0 },
        } },
        { "<previous", "anomaly-rate predecessors use the delivered value domain", 3, {
            { { .value=100, .sum=3000, .min=1000, .max=2000, .count=1, .first=true }, 0 },
            { { .value=50, .sum=3000, .min=1000, .max=2000, .count=1, .first=true }, 1 },
            { { .value=60, .sum=3000, .min=1000, .max=2000, .count=1, .first=true }, 0 },
        } },
        { ">previous", "other operators retain the preceding average", 2, {
            { { .value=55, .sum=110, .min=10, .max=100, .count=2, .first=true }, 0 },
            { { .value=75, .sum=75, .min=75, .max=75, .count=1, .first=true }, 1 },
        } },
    };

    int failed = 0;
    for(size_t i = 0; i < _countof(tests); i++) {
        TG_EXPRESSION e;
        if(!tg_expression_parse(&e, tests[i].condition)) {
            fprintf(stderr, "FAILED [%s]: cannot parse condition\n", tests[i].description);
            failed++;
            continue;
        }

        bool ok = true;
        for(size_t j = 0; j < tests[i].points; j++) {
            NETDATA_DOUBLE share = tg_expression_share(&e, &tests[i].steps[j].point);
            if(share != tests[i].steps[j].share) {
                fprintf(stderr, "FAILED [%s]: point %zu share=%f, expected %f\n",
                        tests[i].description, j, share, tests[i].steps[j].share);
                ok = false;
            }
        }
        if(ok)
            (*passed)++;
        else
            failed++;
    }

    TG_EXPRESSION e;
    bool ok = tg_expression_parse(&e, "<previous");
    ok = ok && !tg_expression_eval(&e, 55, false);
    ok = ok && !tg_expression_eval(&e, 75, false);
    ok = ok && tg_expression_eval(&e, 70, false);
    if(ok)
        (*passed)++;
    else {
        fprintf(stderr, "FAILED [delivered-sample predecessor control]\n");
        failed++;
    }
    return failed;
}

static int test_dyncfg_update_every_boundaries(int *passed) {
    static const struct {
        const char *value_member;
        int expected_code;
        bool expected_every;
        const char *expected_error;
        const char *description;
    } tests[] = {
        { "", HTTP_RESP_OK, false, NULL, "omitted frequency remains optional for user config conversion" },
        { "\"update_every\":0", HTTP_RESP_OK, false, NULL, "zero frequency remains the missing-frequency sentinel" },
        { "\"update_every\":-1", HTTP_RESP_BAD_REQUEST, false, "negative", "negative integer frequency is rejected" },
        { "\"update_every\":\"-1\"", HTTP_RESP_BAD_REQUEST, false, "negative", "negative string frequency is rejected" },
        { "\"update_every\":-4294967295", HTTP_RESP_BAD_REQUEST, false, "negative", "large negative integer cannot wrap positive" },
        { "\"update_every\":\"-4294967295\"", HTTP_RESP_BAD_REQUEST, false, "negative", "large negative string cannot wrap positive" },
        { "\"update_every\":9223372036854775807", HTTP_RESP_BAD_REQUEST, false, "maximum", "out-of-range positive frequency is rejected" },
        { "\"update_every\":1", HTTP_RESP_OK, true, NULL, "minimum positive frequency is accepted" },
        { "\"update_every\":10", HTTP_RESP_OK, true, NULL, "ordinary positive frequency is accepted" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);

        buffer_sprintf(payload,
                       "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                       "\"config\":{\"value\":{%s},\"match\":{\"on\":\"chart\"}}}]}",
                       tests[i].value_member);

        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                    payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        bool has_every = strstr(buffer_tostring(result), "every: ") != NULL;
        bool has_expected_error = !tests[i].expected_error ||
                                  strstr(buffer_tostring(result), tests[i].expected_error) != NULL;

        if(code != tests[i].expected_code || has_every != tests[i].expected_every ||
           !has_expected_error) {
            fprintf(stderr,
                    "FAILED [%s]: code=%d has_every=%d response='%s'\n",
                    tests[i].description, code, has_every, buffer_tostring(result));
            failed++;
        }
        else
            (*passed)++;
    }

    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    buffer_strcat(payload,
                  "{\"format_version\":1,\"rules\":["
                  "{\"enabled\":true,\"type\":\"instance\",\"config\":{"
                  "\"value\":{\"update_every\":1},\"match\":{\"on\":\"first\"}}},"
                  "{\"enabled\":true,\"type\":\"instance\",\"config\":{"
                  "\"value\":{\"update_every\":-1},\"match\":{\"on\":\"second\"}}}]}" );

    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
    if(code != HTTP_RESP_BAD_REQUEST || !strstr(buffer_tostring(result), "negative")) {
        fprintf(stderr,
                "FAILED [negative frequency in a later rule is rejected]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
    }
    else
        (*passed)++;

    return failed;
}

typedef enum {
    DYNCFG_INTEGER_DB_LOOKUP,
    DYNCFG_INTEGER_DELAY,
    DYNCFG_INTEGER_REPEAT,
} DYNCFG_INTEGER_SECTION;

static int test_dyncfg_integer_destination_boundaries(int *passed) {
    static const struct {
        DYNCFG_INTEGER_SECTION section;
        const char *member;
        const char *value;
        int expected_code;
        const char *description;
        const char *expected_text;
        const char *expected_absent_text;
    } tests[] = {
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "-2147483648", HTTP_RESP_OK, "after accepts INT_MIN", "-2147483648s" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "2147483647", HTTP_RESP_OK, "after accepts INT_MAX", "2147483647s" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "-2147483648", HTTP_RESP_OK, "before accepts INT_MIN", "at -2147483648s" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "2147483647", HTTP_RESP_OK, "before accepts INT_MAX", "at 2147483647s" },
        { DYNCFG_INTEGER_DELAY, "up", "-2147483648", HTTP_RESP_OK, "delay up accepts INT_MIN", "-2147483648s" },
        { DYNCFG_INTEGER_DELAY, "up", "2147483647", HTTP_RESP_OK, "delay up accepts INT_MAX", "2147483647s" },
        { DYNCFG_INTEGER_DELAY, "down", "-2147483648", HTTP_RESP_OK, "delay down accepts INT_MIN", "down -2147483648s" },
        { DYNCFG_INTEGER_DELAY, "down", "2147483647", HTTP_RESP_OK, "delay down accepts INT_MAX", "down 2147483647s" },
        { DYNCFG_INTEGER_DELAY, "max", "-2147483648", HTTP_RESP_OK, "delay max accepts INT_MIN", "max -2147483648s" },
        { DYNCFG_INTEGER_DELAY, "max", "2147483647", HTTP_RESP_OK, "delay max accepts INT_MAX", "max 2147483647s" },
        { DYNCFG_INTEGER_REPEAT, "warning", "0", HTTP_RESP_OK, "warning repeat accepts zero", " off" },
        { DYNCFG_INTEGER_REPEAT, "warning", "2147483647", HTTP_RESP_OK, "warning repeat accepts INT_MAX", "warning 2147483647s" },
        { DYNCFG_INTEGER_REPEAT, "critical", "0", HTTP_RESP_OK, "critical repeat accepts zero", " off" },
        { DYNCFG_INTEGER_REPEAT, "critical", "2147483647", HTTP_RESP_OK, "critical repeat accepts INT_MAX", "critical 2147483647s" },

        { DYNCFG_INTEGER_DB_LOOKUP, "after", "1.5", HTTP_RESP_OK, "after preserves fractional-double truncation", "1s" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "true", HTTP_RESP_OK, "after preserves boolean conversion", "1s" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "null", HTTP_RESP_OK, "after preserves null conversion", NULL, "lookup" },
        { DYNCFG_INTEGER_DELAY, "up", "-1.5", HTTP_RESP_OK, "delay preserves negative fractional-double truncation", "-1s" },
        { DYNCFG_INTEGER_DELAY, "up", "false", HTTP_RESP_OK, "delay preserves false conversion", NULL, "delay" },
        { DYNCFG_INTEGER_DELAY, "up", "null", HTTP_RESP_OK, "delay preserves null conversion", NULL, "delay" },
        { DYNCFG_INTEGER_REPEAT, "warning", "1.5", HTTP_RESP_OK, "repeat preserves fractional-double truncation", "warning 1s" },
        { DYNCFG_INTEGER_REPEAT, "warning", "true", HTTP_RESP_OK, "repeat preserves boolean conversion", "warning 1s" },
        { DYNCFG_INTEGER_REPEAT, "warning", "null", HTTP_RESP_OK, "repeat preserves null conversion", " off" },

        { DYNCFG_INTEGER_DB_LOOKUP, "after", "2147483648", HTTP_RESP_BAD_REQUEST, "after rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "after rejects string above INT_MAX" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "-2147483649", HTTP_RESP_BAD_REQUEST, "after rejects integer below INT_MIN" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "\"-2147483649\"", HTTP_RESP_BAD_REQUEST, "after rejects string below INT_MIN" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "2147483648", HTTP_RESP_BAD_REQUEST, "before rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "before rejects string above INT_MAX" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "-2147483649", HTTP_RESP_BAD_REQUEST, "before rejects integer below INT_MIN" },
        { DYNCFG_INTEGER_DB_LOOKUP, "before", "\"-2147483649\"", HTTP_RESP_BAD_REQUEST, "before rejects string below INT_MIN" },

        { DYNCFG_INTEGER_DELAY, "up", "2147483648", HTTP_RESP_BAD_REQUEST, "delay up rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "up", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "delay up rejects string above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "up", "-2147483649", HTTP_RESP_BAD_REQUEST, "delay up rejects integer below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "up", "\"-2147483649\"", HTTP_RESP_BAD_REQUEST, "delay up rejects string below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "down", "2147483648", HTTP_RESP_BAD_REQUEST, "delay down rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "down", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "delay down rejects string above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "down", "-2147483649", HTTP_RESP_BAD_REQUEST, "delay down rejects integer below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "down", "\"-2147483649\"", HTTP_RESP_BAD_REQUEST, "delay down rejects string below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "max", "2147483648", HTTP_RESP_BAD_REQUEST, "delay max rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "max", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "delay max rejects string above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "max", "-2147483649", HTTP_RESP_BAD_REQUEST, "delay max rejects integer below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "max", "\"-2147483649\"", HTTP_RESP_BAD_REQUEST, "delay max rejects string below INT_MIN" },

        { DYNCFG_INTEGER_REPEAT, "warning", "-1", HTTP_RESP_BAD_REQUEST, "warning repeat rejects negative integer" },
        { DYNCFG_INTEGER_REPEAT, "warning", "\"-1\"", HTTP_RESP_BAD_REQUEST, "warning repeat rejects negative string" },
        { DYNCFG_INTEGER_REPEAT, "warning", "2147483648", HTTP_RESP_BAD_REQUEST, "warning repeat rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_REPEAT, "warning", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "warning repeat rejects string above INT_MAX" },
        { DYNCFG_INTEGER_REPEAT, "critical", "-1", HTTP_RESP_BAD_REQUEST, "critical repeat rejects negative integer" },
        { DYNCFG_INTEGER_REPEAT, "critical", "\"-1\"", HTTP_RESP_BAD_REQUEST, "critical repeat rejects negative string" },
        { DYNCFG_INTEGER_REPEAT, "critical", "2147483648", HTTP_RESP_BAD_REQUEST, "critical repeat rejects integer above INT_MAX" },
        { DYNCFG_INTEGER_REPEAT, "critical", "\"2147483648\"", HTTP_RESP_BAD_REQUEST, "critical repeat rejects string above INT_MAX" },

        { DYNCFG_INTEGER_DB_LOOKUP, "after", "2147483648.0", HTTP_RESP_BAD_REQUEST, "after rejects double above INT_MAX" },
        { DYNCFG_INTEGER_DB_LOOKUP, "after", "-2147483649.0", HTTP_RESP_BAD_REQUEST, "after rejects double below INT_MIN" },
        { DYNCFG_INTEGER_DELAY, "up", "2147483648.0", HTTP_RESP_BAD_REQUEST, "delay rejects double above INT_MAX" },
        { DYNCFG_INTEGER_DELAY, "up", "-2147483649.0", HTTP_RESP_BAD_REQUEST, "delay rejects double below INT_MIN" },
        { DYNCFG_INTEGER_REPEAT, "warning", "-1.0", HTTP_RESP_BAD_REQUEST, "repeat rejects negative double" },
        { DYNCFG_INTEGER_REPEAT, "warning", "2147483648.0", HTTP_RESP_BAD_REQUEST, "repeat rejects double above INT_MAX" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);

        buffer_strcat(payload, "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\",\"config\":{");
        switch(tests[i].section) {
            case DYNCFG_INTEGER_DB_LOOKUP:
                if(strcmp(tests[i].member, "before") == 0)
                    buffer_sprintf(payload, "\"value\":{\"database_lookup\":{\"after\":1,\"before\":%s}}",
                                   tests[i].value);
                else
                    buffer_sprintf(payload, "\"value\":{\"database_lookup\":{\"%s\":%s}}",
                                   tests[i].member, tests[i].value);
                break;
            case DYNCFG_INTEGER_DELAY:
                if(strcmp(tests[i].member, "max") == 0)
                    buffer_sprintf(payload, "\"value\":{},\"action\":{\"delay\":{\"up\":1,\"max\":%s}}",
                                   tests[i].value);
                else
                    buffer_sprintf(payload, "\"value\":{},\"action\":{\"delay\":{\"%s\":%s}}",
                                   tests[i].member, tests[i].value);
                break;
            case DYNCFG_INTEGER_REPEAT:
                buffer_sprintf(payload, "\"value\":{},\"action\":{\"repeat\":{\"enabled\":true,\"%s\":%s}}",
                               tests[i].member, tests[i].value);
                break;
        }
        buffer_strcat(payload, ",\"match\":{\"on\":\"chart\"}}}]}" );

        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                    payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        bool has_field_error = tests[i].expected_code == HTTP_RESP_OK ||
                               (strstr(buffer_tostring(result), tests[i].member) &&
                                strstr(buffer_tostring(result), "range"));
        bool has_expected_text = !tests[i].expected_text ||
                                 strstr(buffer_tostring(result), tests[i].expected_text);
        bool lacks_unexpected_text = !tests[i].expected_absent_text ||
                                     !strstr(buffer_tostring(result), tests[i].expected_absent_text);

        if(code != tests[i].expected_code || !has_field_error || !has_expected_text || !lacks_unexpected_text) {
            fprintf(stderr, "FAILED [%s]: code=%d response='%s'\n",
                    tests[i].description, code, buffer_tostring(result));
            failed++;
        }
        else
            (*passed)++;
    }

    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    buffer_strcat(payload,
                  "{\"format_version\":1,\"rules\":["
                  "{\"enabled\":true,\"type\":\"instance\",\"config\":{"
                  "\"value\":{},\"action\":{\"delay\":{\"up\":1}},\"match\":{\"on\":\"first\"}}},"
                  "{\"enabled\":true,\"type\":\"instance\",\"config\":{"
                  "\"value\":{},\"action\":{\"repeat\":{\"enabled\":true,\"warning\":-1}},"
                  "\"match\":{\"on\":\"second\"}}}]}" );

    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
    if(code != HTTP_RESP_BAD_REQUEST || !strstr(buffer_tostring(result), "warning") ||
       !strstr(buffer_tostring(result), "range")) {
        fprintf(stderr,
                "FAILED [invalid repeat in a later rule rejects the complete prototype]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
    }
    else
        (*passed)++;

    return failed;
}

static int test_dyncfg_delay_multiplier_boundaries(int *passed) {
    static const struct {
        const char *multiplier;
        int expected_code;
        const char *description;
    } tests[] = {
        { "0", HTTP_RESP_OK, "zero multiplier remains accepted" },
        { "-1", HTTP_RESP_OK, "negative multiplier remains accepted" },
        { "0.5", HTTP_RESP_OK, "fractional multiplier remains accepted" },
        { "9223372036854775807", HTTP_RESP_OK, "maximum int64 multiplier remains accepted" },
        { "-9223372036854775808", HTTP_RESP_OK, "minimum int64 multiplier remains accepted" },
        { "3.4028234663852886e38", HTTP_RESP_OK, "FLT_MAX multiplier remains accepted" },
        { "3.4028236e38", HTTP_RESP_BAD_REQUEST, "value above FLT_MAX is rejected before narrowing" },
        { "1e100", HTTP_RESP_BAD_REQUEST, "large finite double is rejected before narrowing" },
        { "\"nan\"", HTTP_RESP_BAD_REQUEST, "NaN string is rejected" },
        { "\"inf\"", HTTP_RESP_BAD_REQUEST, "infinity string is rejected" },
        { "null", HTTP_RESP_BAD_REQUEST, "null multiplier is rejected" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);

        buffer_sprintf(payload,
                       "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                       "\"config\":{\"value\":{},\"action\":{\"delay\":{\"up\":1,\"down\":0,\"max\":10,"
                       "\"multiplier\":%s}},\"match\":{\"on\":\"chart\"}}}]}",
                       tests[i].multiplier);

        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                    payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        bool has_expected_error = code == HTTP_RESP_OK || strstr(buffer_tostring(result), "multiplier") != NULL;

        if(code != tests[i].expected_code || !has_expected_error) {
            fprintf(stderr, "FAILED [%s]: code=%d response='%s'\n",
                    tests[i].description, code, buffer_tostring(result));
            failed++;
        }
        else
            (*passed)++;
    }

    return failed;
}

static int run_delay_parse_case(
    const char *input, int initial_max,
    int expected_up, int expected_down, int expected_max, float expected_multiplier,
    const char *description) {
    char buffer[256];
    strncpyz(buffer, input, sizeof(buffer) - 1);

    int up = 123;
    int down = 456;
    int max = initial_max;
    float multiplier = 7.0f;

    int result = health_parse_delay(1, "unittest", buffer, &up, &down, &max, &multiplier);
    if(!result || up != expected_up || down != expected_down || max != expected_max ||
       multiplier != expected_multiplier) {
        fprintf(stderr,
                "FAILED [%s]: result=%d up=%d down=%d max=%d multiplier=%g\n",
                description, result, up, down, max, (double)multiplier);
        return 1;
    }

    return 0;
}

static int test_delay_parser_multiplier_boundaries(int *passed) {
    static const struct {
        const char *input;
        int initial_max;
        int expected_up;
        int expected_down;
        int expected_max;
        float expected_multiplier;
        const char *description;
    } tests[] = {
        { "up 10s", 0, 10, 0, 10, 1.0f, "omitted values keep documented defaults" },
        { "down 15m multiplier 1.5", 0, 0, 900, 1350, 1.5f, "ordinary fractional multiplier" },
        { "up 3s multiplier 0.5", 0, 3, 0, 1, 0.5f, "fractional product truncates toward zero" },
        { "up -3s multiplier 1.5", 0, -3, 0, 0, 1.5f, "negative duration preserves zero default max" },
        { "up 10s multiplier 2 max 7s", 0, 10, 0, 7, 2.0f, "explicit maximum remains authoritative" },
        { "up 10s multiplier 0", 0, 10, 0, 10, 1.0f, "zero multiplier uses text default" },
        { "up 10s multiplier -2", 0, 10, 0, 10, 1.0f, "negative multiplier uses text default" },
        { "up 10s multiplier nan", 0, 10, 0, 10, 1.0f, "NaN multiplier uses text default" },
        { "up 10s multiplier inf", 0, 10, 0, 10, 1.0f, "infinite multiplier uses text default" },
        // a repeated 'multiplier' token used to keep the rejected value, because the first valid one
        // had already set the given-multiplier flag and suppressed the default below
        { "up 10s multiplier 2 multiplier nan", 0, 10, 0, 10, 1.0f,
          "NaN after a valid multiplier uses text default" },
        { "up 10s multiplier 2 multiplier inf", 0, 10, 0, 10, 1.0f,
          "infinite multiplier after a valid one uses text default" },
        { "up 10s multiplier 2 multiplier -5", 0, 10, 0, 10, 1.0f,
          "negative multiplier after a valid one uses text default" },
        { "up 10s multiplier 2 multiplier 0", 0, 10, 0, 10, 1.0f,
          "zero multiplier after a valid one uses text default" },
        { "up 10s multiplier nan multiplier 2", 0, 10, 0, 20, 2.0f,
          "valid multiplier after a rejected one is honoured" },
        { "max 7s", 0, 0, 0, 7, 1.0f, "explicit maximum with omitted delays" },
        { "up 2s", 5, 2, 0, 5, 1.0f, "prior larger maximum remains unchanged" },
        { "up 16777220s", 16777219, 16777220, 0, 16777219, 1.0f,
          "prior maximum preserves the existing float comparison" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        int rc = run_delay_parse_case(
            tests[i].input, tests[i].initial_max,
            tests[i].expected_up, tests[i].expected_down, tests[i].expected_max,
            tests[i].expected_multiplier, tests[i].description);
        failed += rc;
        if(!rc)
            (*passed)++;
    }

    char input[256];
    snprintfz(input, sizeof(input), "up %ds", INT_MAX);
    int rc = run_delay_parse_case(input, 0, INT_MAX, 0, INT_MAX, 1.0f,
                                  "INT_MAX duration has a representable default maximum");
    failed += rc;
    if(!rc)
        (*passed)++;

    snprintfz(input, sizeof(input), "up %ds", INT_MAX);
    rc = run_delay_parse_case(input, INT_MAX - 1, INT_MAX, 0, INT_MAX - 1, 1.0f,
                              "rounded INT_MAX product preserves the prior maximum comparison");
    failed += rc;
    if(!rc)
        (*passed)++;

    snprintfz(input, sizeof(input), "down %ds multiplier 2", INT_MIN);
    rc = run_delay_parse_case(input, 0, 0, INT_MIN, 0, 2.0f,
                              "INT_MIN negative product does not change the default maximum");
    failed += rc;
    if(!rc)
        (*passed)++;

    snprintfz(input, sizeof(input), "up 1s multiplier %a", (double)FLT_MAX);
    rc = run_delay_parse_case(input, 0, 1, 0, INT_MAX, FLT_MAX,
                              "largest finite multiplier bounds the omitted maximum");
    failed += rc;
    if(!rc)
        (*passed)++;

    return failed;
}

static int test_delay_multiplier_runtime_boundaries(int *passed) {
    static const struct {
        int delay;
        float multiplier;
        int maximum;
        int expected;
        const char *description;
    } tests[] = {
        { 10, 1.5f, 100, 15, "ordinary multiplication" },
        { 3, 1.5f, 100, 4, "positive fractional truncation" },
        { -3, 1.5f, 100, -4, "negative fractional truncation" },
        { 10, 2.0f, 15, 15, "configured maximum clamps product" },
        { 10, 2.0f, -5, -5, "negative configured maximum keeps existing clamp semantics" },
        { 10, 0.0f, 100, 0, "zero Dynamic Configuration multiplier" },
        { 10, -2.0f, 100, -20, "negative Dynamic Configuration multiplier" },
        { INT_MAX, 1.0f, INT_MAX, INT_MAX, "INT_MAX float rounding is bounded" },
        { INT_MAX, 0.5f, INT_MAX, 1073741824, "large representable product keeps float rounding" },
        { INT_MIN, 2.0f, INT_MAX, INT_MIN, "negative out-of-range product uses lower endpoint" },
        { INT_MAX, -1.0f, INT_MAX, INT_MIN, "negative boundary product remains representable" },
        { INT_MIN, -1.0f, 17, 17, "positive out-of-range product uses configured maximum" },
        { 1, FLT_MAX, 123, 123, "largest positive finite multiplier uses configured maximum" },
        { -1, FLT_MAX, INT_MAX, INT_MIN, "largest negative product uses lower endpoint" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        int actual = health_delay_apply_multiplier(tests[i].delay, tests[i].multiplier, tests[i].maximum);
        if(actual != tests[i].expected) {
            fprintf(stderr, "FAILED [%s]: expected=%d actual=%d\n",
                    tests[i].description, tests[i].expected, actual);
            failed++;
        }
        else
            (*passed)++;
    }

    return failed;
}

static int test_prototype_rejects_non_finite_delay_multiplier(int *passed) {
    static const float tests[] = { NAN, INFINITY, -INFINITY };
    int failed = 0;

    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        RRD_ALERT_PROTOTYPE ap = { 0 };
        ap.match.on.chart = string_strdupz("chart");
        ap.config.name = string_strdupz("unittest");
        ap.config.source = string_strdupz("unittest");
        ap.config.update_every = 1;
        ap.config.delay_multiplier = tests[i];

        const char *failed_at = NULL;
        int error = 0;
        ap.config.calculation = expression_parse("1", &failed_at, &error);

        const char *msg = NULL;
        if(!ap.config.calculation || health_prototype_add(&ap, false, &msg) || !msg ||
           strcmp(msg, "non-finite delay multiplier") != 0) {
            fprintf(stderr,
                    "FAILED [prototype rejects non-finite delay multiplier %g]: msg='%s'\n",
                    (double)tests[i], msg ? msg : "");
            failed++;
        }
        else
            (*passed)++;

        health_prototype_cleanup(&ap);
    }

    RRD_ALERT_PROTOTYPE ap = { 0 };
    ap.match.on.chart = string_strdupz("chart");
    ap.config.name = string_strdupz("unittest");
    ap.config.source = string_strdupz("unittest");
    ap.config.update_every = 1;
    ap.config.delay_multiplier = 1.0f;

    const char *failed_at = NULL;
    int error = 0;
    ap.config.calculation = expression_parse("1", &failed_at, &error);

    // every rule of the chain is validated, so this one has to be valid apart from its multiplier
    // for the test to still be about the multiplier
    RRD_ALERT_PROTOTYPE *second = callocz(1, sizeof(*second));
    second->match.on.chart = string_strdupz("chart");
    second->config.name = string_strdupz("unittest");
    second->config.source = string_strdupz("unittest");
    second->config.update_every = 1;
    second->config.calculation = expression_parse("1", &failed_at, &error);
    second->config.delay_multiplier = NAN;
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(ap._internal.next, second, _internal.prev, _internal.next);

    const char *msg = NULL;
    if(!ap.config.calculation || health_prototype_add(&ap, false, &msg) || !msg ||
       strcmp(msg, "non-finite delay multiplier") != 0) {
        fprintf(stderr, "FAILED [prototype rejects non-finite multiplier in later rule]: msg='%s'\n",
                msg ? msg : "");
        failed++;
    }
    else
        (*passed)++;

    health_prototype_cleanup(&ap);

    return failed;
}

static int test_prototype_rejects_non_positive_update_every(int *passed) {
    static const int tests[] = { -1, 0 };
    int failed = 0;

    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        RRD_ALERT_PROTOTYPE ap = { 0 };
        ap.match.on.chart = string_strdupz("chart");
        ap.config.name = string_strdupz("unittest");
        ap.config.source = string_strdupz("unittest");
        ap.config.update_every = tests[i];

        const char *msg = NULL;
        if(health_prototype_add(&ap, false, &msg) || !msg || strcmp(msg, "missing update frequency") != 0) {
            fprintf(stderr,
                    "FAILED [prototype rejects update_every=%d]: msg='%s'\n",
                    tests[i], msg ? msg : "");
            failed++;
        }
        else
            (*passed)++;

        health_prototype_cleanup(&ap);
    }

    return failed;
}

// netdata/netdata#23483: a rule with no 'on' used to be accepted whenever it was not the head of
// the same-name chain, and health_prototype_matches_rrdset() then attached it to every chart of the
// host - e.g. the system.cpu 10min_cpu_usage template firing on service.*_cpu_utilization charts.
static void unittest_prototype_fill_valid_rule(RRD_ALERT_PROTOTYPE *ap, bool is_template) {
    ap->match.enabled = true;
    ap->match.is_template = is_template;

    if(is_template)
        ap->match.on.context = string_strdupz("system.cpu");
    else
        ap->match.on.chart = string_strdupz("system.cpu");

    ap->config.name = string_strdupz("unittest");
    ap->config.source = string_strdupz("unittest");
    ap->config.update_every = 1;
    ap->config.delay_multiplier = 1.0f;

    const char *failed_at = NULL;
    int error = 0;
    ap->config.calculation = expression_parse("1", &failed_at, &error);
}

static int test_prototype_rejects_missing_on(int *passed) {
    struct {
        bool is_template;
        bool on_later_rule;
        const char *expected_msg;
        const char *description;
    } tests[] = {
        { true,  false, "missing match 'on' parameter for context",
          "template head without a context" },
        { false, false, "missing match 'on' parameter for instance",
          "instance head without a chart" },
        { true,  true,  "missing match 'on' parameter for context",
          "template rule after the head without a context" },
        { false, true,  "missing match 'on' parameter for instance",
          "instance rule after the head without a chart" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        RRD_ALERT_PROTOTYPE ap = { 0 };
        RRD_ALERT_PROTOTYPE *bad = &ap;

        unittest_prototype_fill_valid_rule(&ap, tests[i].is_template);

        if(tests[i].on_later_rule) {
            bad = callocz(1, sizeof(*bad));
            unittest_prototype_fill_valid_rule(bad, tests[i].is_template);
            DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(ap._internal.next, bad, _internal.prev, _internal.next);
        }

        // drop the 'on' of the rule under test; both union members alias the same pointer
        string_freez(bad->match.on.context);
        bad->match.on.context = NULL;

        const char *msg = NULL;
        if(!ap.config.calculation || health_prototype_add(&ap, false, &msg) || !msg ||
           strcmp(msg, tests[i].expected_msg) != 0) {
            fprintf(stderr, "FAILED [prototype rejects %s]: msg='%s'\n",
                    tests[i].description, msg ? msg : "");
            failed++;
        }
        else
            (*passed)++;

        health_prototype_cleanup(&ap);
    }

    return failed;
}

static int test_prototype_without_on_matches_nothing(int *passed) {
    struct {
        bool is_template;
        const char *on;
        const char *chart;
        const char *context;
        bool expected_match;
        const char *description;
    } tests[] = {
        { true,  NULL, "service.not-services_cpu_utilization", "service.cpu_utilization", false,
          "template without a context matches nothing" },
        { false, NULL, "service.not-services_cpu_utilization", "service.cpu_utilization", false,
          "instance without a chart matches nothing" },
        { true, "system.cpu", "service.not-services_cpu_utilization", "service.cpu_utilization", false,
          "system CPU template does not match the reported service chart" },
        { true, "system.cpu", "system.cpu", "system.cpu", true,
          "system CPU template still matches the intended chart" },
        { true, "service.cpu_utilization", "service.not-services_cpu_utilization", "service.cpu_utilization", true,
          "template of this context matches" },
        { false, "service.not-services_cpu_utilization", "service.not-services_cpu_utilization", "service.cpu_utilization", true,
          "instance of this chart matches" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        // health_prototype_matches_rrdset() only reads these chart fields.
        RRDSET st = { 0 };
        st.id = string_strdupz(tests[i].chart);
        st.name = string_dup(st.id);
        st.context = string_strdupz(tests[i].context);

        RRD_ALERT_PROTOTYPE ap = { 0 };
        ap.match.enabled = true;
        ap.match.is_template = tests[i].is_template;
        ap.match.on.context = tests[i].on ? string_strdupz(tests[i].on) : NULL;

        bool matched = health_prototype_matches_rrdset(&st, &ap);
        if(matched != tests[i].expected_match) {
            fprintf(stderr, "FAILED [%s]: expected=%s actual=%s\n",
                    tests[i].description,
                    tests[i].expected_match ? "match" : "no match",
                    matched ? "match" : "no match");
            failed++;
        }
        else
            (*passed)++;

        rrd_alert_match_cleanup(&ap.match);
        string_freez(st.context);
        string_freez(st.name);
        string_freez(st.id);
    }

    return failed;
}

static int test_dyncfg_rejects_empty_on(int *passed) {
    // string_strdupz("") returns NULL, so an empty 'on' must be refused at the payload boundary
    // instead of silently becoming a rule that matches every chart
    static const char *payloads[] = {
        // empty 'on' on the only rule
        "{\"format_version\":1,\"name\":\"unittest\",\"rules\":[{\"enabled\":true,\"type\":\"template\","
        "\"config\":{\"match\":{\"on\":\"\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"
        "\"value\":{\"database_lookup\":{\"after\":-600,\"before\":0,\"time_group\":\"average\","
        "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"\"},"
        "\"update_every\":60},\"conditions\":{\"warning_condition\":\"$this>1\",\"critical_condition\":\"\"}}}]}",

        // valid first rule, empty 'on' on the second - the netdata/netdata#23483 shape
        "{\"format_version\":1,\"name\":\"unittest\",\"rules\":[{\"enabled\":true,\"type\":\"template\","
        "\"config\":{\"match\":{\"on\":\"system.cpu\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"
        "\"value\":{\"database_lookup\":{\"after\":-600,\"before\":0,\"time_group\":\"average\","
        "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"\"},"
        "\"update_every\":60},\"conditions\":{\"warning_condition\":\"$this>1\",\"critical_condition\":\"\"}}},"
        "{\"enabled\":true,\"type\":\"template\","
        "\"config\":{\"match\":{\"on\":\"\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"
        "\"value\":{\"database_lookup\":{\"after\":-600,\"before\":0,\"time_group\":\"average\","
        "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"\"},"
        "\"update_every\":60},\"conditions\":{\"warning_condition\":\"$this>1\",\"critical_condition\":\"\"}}}]}",
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(payloads) / sizeof(payloads[0]); i++) {
        CLEAN_BUFFER *error = buffer_create(0, NULL);
        RRD_ALERT_PROTOTYPE *ap =
            health_prototype_payload_parse(payloads[i], strlen(payloads[i]), error, "unittest", JSONC_REQUIRED);

        if(ap) {
            fprintf(stderr, "FAILED [dyncfg rejects empty 'on', payload %zu]: payload was accepted\n", i);
            health_prototype_free(ap);
            failed++;
        }
        else if(!strstr(buffer_tostring(error), "cannot be empty")) {
            fprintf(stderr, "FAILED [dyncfg rejects empty 'on', payload %zu]: error='%s'\n",
                    i, buffer_tostring(error));
            failed++;
        }
        else
            (*passed)++;
    }

    return failed;
}

static int test_dyncfg_rejection_keeps_detail_in_response(int *passed) {
    static const char sentinel[] = "unittest-rejection-detail";
    static const char payload[] =
        "{\"format_version\":1,\"name\":\"unittest\",\"rules\":[{\"enabled\":true,\"type\":\"template\","
        "\"config\":{\"match\":{\"on\":\"system.cpu\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"
        "\"value\":{\"database_lookup\":{\"after\":-600,\"before\":0,\"time_group\":\"average\","
        "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"\"},"
        "\"update_every\":60},\"conditions\":{\"warning_condition\":\"unittest-rejection-detail(\","
        "\"critical_condition\":\"\"}}}]}";

    CLEAN_BUFFER *request = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    buffer_strcat(request, payload);
    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, "unittest", request, NULL, NULL,
                                result, HTTP_ACCESS_NONE, NULL, NULL);
    if(code != HTTP_RESP_BAD_REQUEST || !strstr(buffer_tostring(result), sentinel)) {
        fprintf(stderr, "FAILED [dyncfg rejection detail]: code=%d response='%s'\n", code, buffer_tostring(result));
        return 1;
    }

    (*passed)++;
    return 0;
}

#define UNITTEST_EXEC_RULE                                                                                        \
    "{\"enabled\":true,\"type\":\"template\","                                                                    \
    "\"config\":{\"match\":{\"on\":\"system.cpu\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"            \
    "\"value\":{\"database_lookup\":{\"after\":-600,\"before\":0,\"time_group\":\"average\","                     \
    "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"\"},"                     \
    "\"update_every\":60},\"conditions\":{\"warning_condition\":\"$this>1\",\"critical_condition\":\"\"}%s}}"

// one 'action' member for a rule: NULL leaves 'execute' out of the payload
static void unittest_exec_action(char *dst, size_t size, const char *exec) {
    if(exec)
        snprintfz(dst, size, ",\"action\":{\"execute\":\"%s\",\"recipient\":\"sysadmin\"}", exec);
    else
        snprintfz(dst, size, ",\"action\":{\"recipient\":\"sysadmin\"}");
}

static void unittest_exec_payload(BUFFER *wb, const char *exec1, const char *exec2) {
    char action1[FILENAME_MAX + 100], action2[FILENAME_MAX + 100];
    unittest_exec_action(action1, sizeof(action1), exec1);
    unittest_exec_action(action2, sizeof(action2), exec2);

    buffer_flush(wb);
    buffer_strcat(wb, "{\"format_version\":1,\"name\":\"unittest\",\"rules\":[");
    buffer_sprintf(wb, UNITTEST_EXEC_RULE, action1);
    buffer_strcat(wb, ",");
    buffer_sprintf(wb, UNITTEST_EXEC_RULE, action2);
    buffer_strcat(wb, "]}");
}

static int test_dyncfg_exec_is_agent_local(int *passed) {
    static const char custom[] = "/usr/bin/unittest-custom-notifier";

    // the agent's default is only set when health starts; give the test one if needed
    STRING *saved_default = health_globals.config.default_exec;
    if(!saved_default)
        health_globals.config.default_exec = string_strdupz("/usr/libexec/netdata/plugins.d/alarm-notify.sh");
    const char *def = string2str(health_globals.config.default_exec);

    struct {
        const char *exec1;
        const char *exec2;
        bool replay;
        bool allowed;
        bool exec_cleared;  // a replayed custom program is replaced by the default
    } tests[] = {
        { NULL,   NULL,   false, true,  false },
        { "",     "",     false, true,  false },
        { def,    def,    false, true,  false },
        { custom, NULL,   false, false, false },
        { def,    custom, false, false, false },
        { custom, NULL,   true,  true,  true  },
        { NULL,   custom, true,  true,  true  },
    };

    int failed = 0;
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        CLEAN_BUFFER *error = buffer_create(0, NULL);
        unittest_exec_payload(payload, tests[i].exec1, tests[i].exec2);

        RRD_ALERT_PROTOTYPE *ap = health_prototype_payload_parse(
            buffer_tostring(payload), buffer_strlen(payload), error, "unittest", JSONC_REQUIRED);
        if(!ap) {
            fprintf(stderr, "FAILED [dyncfg exec case %zu]: payload did not parse: %s\n", i, buffer_tostring(error));
            failed++;
            continue;
        }

        bool allowed = health_prototype_exec_is_allowed(ap, tests[i].replay, error);
        bool custom_left = false;
        for(RRD_ALERT_PROTOTYPE *t = ap; t; t = t->_internal.next)
            if(t->config.exec && t->config.exec != health_globals.config.default_exec)
                custom_left = true;

        if(allowed != tests[i].allowed ||
           (allowed && custom_left) ||
           (!allowed && strstr(buffer_tostring(error), custom)) ||
           (tests[i].exec_cleared && (ap->config.exec || ap->_internal.next->config.exec))) {
            fprintf(stderr, "FAILED [dyncfg exec case %zu]: allowed=%d custom_left=%d error='%s'\n",
                    i, allowed, custom_left, buffer_tostring(error));
            failed++;
        }
        else
            (*passed)++;

        health_prototype_free(ap);
    }

    // through the dyncfg handler: a live add is refused and the program is not echoed back
    {
        CLEAN_BUFFER *result = buffer_create(0, NULL);
        unittest_exec_payload(payload, custom, NULL);
        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, "unittest", payload, NULL, NULL,
                                    result, HTTP_ACCESS_NONE, NULL, NULL);
        if(code != HTTP_RESP_BAD_REQUEST || strstr(buffer_tostring(result), custom) ||
           !strstr(buffer_tostring(result), "notification program")) {
            fprintf(stderr, "FAILED [dyncfg live add with a custom program]: code=%d response='%s'\n",
                    code, buffer_tostring(result));
            failed++;
        }
        else
            (*passed)++;
    }

    if(!saved_default) {
        string_freez(health_globals.config.default_exec);
        health_globals.config.default_exec = NULL;
    }

    return failed;
}

static int test_file_invalid_same_name_rule_is_skipped(int *passed) {
    const char *tmpdir = getenv("TMPDIR");
    if(!tmpdir || !*tmpdir)
        tmpdir = P_tmpdir;

    char filename[FILENAME_MAX + 1];
    snprintfz(filename, sizeof(filename), "%s/netdata-health-config-unittest-XXXXXX", tmpdir);
    int fd = mkstemp(filename);
    if(fd == -1) {
        fprintf(stderr, "FAILED [file invalid same-name rule]: cannot create fixture\n");
        return 1;
    }

    FILE *fp = fdopen(fd, "w");
    if(!fp) {
        fprintf(stderr, "FAILED [file invalid same-name rule]: cannot open fixture\n");
        close(fd);
        unlink(filename);
        return 1;
    }

    fputs(
        "template: 10min_cpu_usage\n"
        "on: system.cpu\n"
        "host labels: _os=linux\n"
        "every: 1s\n"
        "calc: 1\n\n"
        "template: 10min_cpu_usage\n"
        "on: system.cpu\n"
        "host labels: _os=windows\n"
        "every: 1s\n"
        "calc: 1\n\n"
        "template: 10min_cpu_usage\n"
        "host labels: _os=freebsd\n"
        "every: 1s\n"
        "calc: 1\n\n"
        "template: unittest_unrelated\n"
        "on: system.cpu\n"
        "every: 1s\n"
        "calc: 1\n",
        fp);
    fclose(fp);

    health_init_prototypes();
    dictionary_flush(health_globals.prototypes.dict);

    int failed = 0;
    // healthconfigtest does not initialize db_meta, so prototype persistence logs SQLITE_MISUSE.
    bool loaded = health_readfile(filename, NULL, false) == 1;
    RRD_ALERT_PROTOTYPE *cpu = dictionary_get(health_globals.prototypes.dict, "10min_cpu_usage");
    RRD_ALERT_PROTOTYPE *windows = NULL;
    size_t cpu_rules = 0;
    for(RRD_ALERT_PROTOTYPE *t = cpu; t; t = t->_internal.next) {
        cpu_rules++;
        if(t->match.host_labels && strcmp(string2str(t->match.host_labels), "_os=windows") == 0)
            windows = t;
    }

    RRDSET system_cpu = { 0 };
    system_cpu.id = string_strdupz("system.cpu");
    system_cpu.name = string_dup(system_cpu.id);
    system_cpu.context = string_dup(system_cpu.id);

    RRDSET service_cpu = { 0 };
    service_cpu.id = string_strdupz("service.not-services_cpu_utilization");
    service_cpu.name = string_dup(service_cpu.id);
    service_cpu.context = string_strdupz("service.cpu_utilization");

    if(!loaded || !cpu || cpu_rules != 2 || !windows ||
       !health_prototype_matches_rrdset(&system_cpu, windows) ||
       health_prototype_matches_rrdset(&service_cpu, windows) ||
       !dictionary_get(health_globals.prototypes.dict, "unittest_unrelated")) {
        fprintf(stderr, "FAILED [file invalid same-name rule]: valid Windows rule was not retained and correctly scoped\n");
        failed++;
    }
    else
        (*passed)++;

    string_freez(service_cpu.context);
    string_freez(service_cpu.name);
    string_freez(service_cpu.id);
    string_freez(system_cpu.context);
    string_freez(system_cpu.name);
    string_freez(system_cpu.id);
    dictionary_flush(health_globals.prototypes.dict);
    unlink(filename);
    return failed;
}

// An alert reaches the agent as JSON (dyncfg) and leaves it as a `.conf`
// line, so the condition has to survive that round trip byte for byte -
// otherwise exporting and re-importing an alert silently rewrites it, and
// its configuration hash churns on every restart.
static int test_dyncfg_time_group_round_trip(int *passed) {
    static const struct {
        const char *time_group;
        const char *members;             // condition members of database_lookup
        const char *expected_lookup;     // the `lookup:` value the export must produce
        RRDR_TIME_GROUPING expected_group;
        const char *expected_options;    // NULL when the grouping keeps no expression
        ALERT_LOOKUP_TIME_GROUP_CONDITION expected_condition;
        NETDATA_DOUBLE expected_value;
        const char *description;
    } tests[] = {
        { "percentage-of-time", "\"time_group_condition\":\">=\",\"time_group_value\":1,\"time_group_options\":\">=1\"",
          "percentage-of-time(>=1) -1m", RRDR_GROUPING_PERCENTAGE_OF_TIME, ">=1",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER_EQUAL, 1,
          "percentage-of-time keeps its threshold" },

        { "number-of-flaps", "\"time_group_condition\":\"==\",\"time_group_value\":0,\"time_group_options\":\"==gap\"",
          "number-of-flaps(==gap) -1m", RRDR_GROUPING_NUMBER_OF_FLAPS, "==gap",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_EQUAL, NAN,
          "a gap token survives the round trip" },

        { "number-of-times", "\"time_group_condition\":\"<\",\"time_group_value\":0,\"time_group_options\":\"<previous\"",
          "number-of-times(<previous) -1m", RRDR_GROUPING_NUMBER_OF_TIMES, "<previous",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_LESS, NAN,
          "the predecessor keyword survives the round trip" },

        { "percentage-of-samples", "\"time_group_options\":\">\"",
          "percentage-of-samples(>) -1m", RRDR_GROUPING_COUNTIF, ">",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER, 0,
          "an omitted operand keeps its operator and zero target" },

        // the legacy shape: alerts written before the expression existed
        // carry only the condition/value pair. The export normalises the
        // name to the canonical one and writes the pair out as the
        // equivalent expression; the alert MUST come back as the same
        // grouping running the same condition
        { "countif", "\"time_group_condition\":\"!=\",\"time_group_value\":0",
          "percentage-of-samples(!=0.00) -1m", RRDR_GROUPING_COUNTIF, "!=0.00",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0,
          "a legacy countif alert round trips on its condition pair" },

        { "percentage-of-time", "\"time_group_condition\":\"!=\",\"time_group_value\":null",
          "percentage-of-time(!=0.00) -1m", RRDR_GROUPING_PERCENTAGE_OF_TIME, "!=0.00",
          ALERT_LOOKUP_TIME_GROUP_CONDITION_NOT_EQUAL, 0,
          "a null legacy condition value keeps the omitted-operand zero default" },

        // untouched by the expression grammar - proves we did not widen it.
        // `percentile95` is the canonical echo of the percentile enum and
        // predates this work
        { "percentile", "\"time_group_value\":95",
          "percentile95(95.00) -1m", RRDR_GROUPING_PERCENTILE, NULL,
          DC_COND, 95,
          "percentile still round trips on its numeric argument" },
    };

    int failed = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);

        buffer_sprintf(payload,
                       "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                       "\"config\":{\"value\":{\"update_every\":1,\"database_lookup\":{"
                       "\"after\":-60,\"time_group\":\"%s\",%s}},"
                       "\"match\":{\"on\":\"chart\"}}}]}",
                       tests[i].time_group, tests[i].members);

        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                    payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        if(code != HTTP_RESP_OK) {
            fprintf(stderr, "FAILED [%s]: export failed with code=%d response='%s'\n",
                    tests[i].description, code, buffer_tostring(result));
            failed++;
            continue;
        }

        // pull the `lookup:` line back out of the exported configuration
        const char *found = strstr(buffer_tostring(result), "lookup: ");
        if(!found) {
            fprintf(stderr, "FAILED [%s]: no lookup line in the exported config:\n%s\n",
                    tests[i].description, buffer_tostring(result));
            failed++;
            continue;
        }

        char lookup[512];
        found += strlen("lookup: ");
        const char *eol = strchr(found, '\n');
        size_t len = eol ? (size_t)(eol - found) : strlen(found);
        if(len >= sizeof(lookup)) len = sizeof(lookup) - 1;
        memcpy(lookup, found, len);
        lookup[len] = '\0';

        if(strcmp(lookup, tests[i].expected_lookup) != 0) {
            fprintf(stderr, "FAILED [%s]: exported 'lookup: %s', want 'lookup: %s'\n",
                    tests[i].description, lookup, tests[i].expected_lookup);
            failed++;
            continue;
        }

        // and feed it back through the config parser, the way a restart does
        struct rrd_alert_config ac = { 0 };
        ac.time_group_value = NAN;

        if(!health_parse_db_lookup(1, "unittest", lookup, &ac)) {
            fprintf(stderr, "FAILED [%s]: the exported lookup does not parse back: '%s'\n",
                    tests[i].description, tests[i].expected_lookup);
            failed++;
        }
        else {
            int errors = 0;

            if(ac.time_group != tests[i].expected_group) {
                fprintf(stderr, "FAILED [%s]: re-parsed group %u, want %u\n",
                        tests[i].description, (unsigned)ac.time_group, (unsigned)tests[i].expected_group);
                errors++;
            }

            const char *options = ac.time_group_options ? string2str(ac.time_group_options) : NULL;
            if((options == NULL) != (tests[i].expected_options == NULL) ||
               (options && strcmp(options, tests[i].expected_options) != 0)) {
                fprintf(stderr, "FAILED [%s]: re-parsed options '%s', want '%s'\n",
                        tests[i].description, options ? options : "(none)",
                        tests[i].expected_options ? tests[i].expected_options : "(none)");
                errors++;
            }

            if(tests[i].expected_condition != DC_COND && ac.time_group_condition != tests[i].expected_condition) {
                fprintf(stderr, "FAILED [%s]: re-parsed condition %d, want %d\n",
                        tests[i].description, ac.time_group_condition, tests[i].expected_condition);
                errors++;
            }

            if(isnan(tests[i].expected_value) && !isnan(ac.time_group_value)) {
                fprintf(stderr, "FAILED [%s]: re-parsed value %f, want it unset\n",
                        tests[i].description, (double)ac.time_group_value);
                errors++;
            }
            else if(!isnan(tests[i].expected_value) &&
                    (isnan(ac.time_group_value) || fabsl(ac.time_group_value - tests[i].expected_value) > 0.0001)) {
                fprintf(stderr, "FAILED [%s]: re-parsed value %f, want %f\n",
                        tests[i].description, (double)ac.time_group_value, (double)tests[i].expected_value);
                errors++;
            }

            if(errors)
                failed += errors;
            else
                (*passed)++;
        }

        string_freez(ac.dimensions);
        string_freez(ac.time_group_options);
    }

    return failed;
}

static void dyncfg_required_condition_payload(BUFFER *payload, const char *condition_members) {
    buffer_flush(payload);
    buffer_sprintf(payload,
                   "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                   "\"config\":{\"value\":{\"update_every\":1,\"database_lookup\":{"
                   "\"after\":-60,\"before\":0,\"time_group\":\"percentage-of-time\",%s%s"
                   "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"*\"}},"
                   "\"match\":{\"on\":\"chart\",\"host_labels\":\"*\",\"instance_labels\":\"*\"}}}]}",
                   condition_members, *condition_members ? "," : "");
}

// ADD and UPDATE parse with JSONC_REQUIRED. They must accept the new
// authoritative expression without making clients duplicate its derived
// legacy condition/value pair, while old pair-only payloads remain valid.
static int test_dyncfg_required_time_group_options(int *passed) {
    static const char *name = "unittest-dyncfg-time-group-options";
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    int failed = 0;
    bool added = false;
    bool initialized_prototypes = !health_globals.prototypes.dict;

    if(initialized_prototypes) {
        health_init_prototypes();
        health_dyncfg_register_all_prototypes();
    }

    dyncfg_required_condition_payload(payload, "\"time_group_options\":\">\"");
    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, name,
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [DYNCFG ADD accepts options-only condition]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
        goto cleanup;
    }
    added = true;
    (*passed)++;

    buffer_flush(result);
    dyncfg_required_condition_payload(payload, "\"time_group_options\":\"   \"");
    code = dyncfg_health_cb(NULL, "health:alert:prototype:unittest-dyncfg-time-group-options",
                            DYNCFG_CMD_UPDATE, NULL, payload, NULL, NULL, result,
                            HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [DYNCFG UPDATE accepts blank options-only zero condition]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
    }
    else
        (*passed)++;

    buffer_flush(result);
    dyncfg_required_condition_payload(
        payload, "\"time_group_condition\":\"!=\",\"time_group_value\":2");
    code = dyncfg_health_cb(NULL, "health:alert:prototype:unittest-dyncfg-time-group-options",
                            DYNCFG_CMD_UPDATE, NULL, payload, NULL, NULL, result,
                            HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [DYNCFG UPDATE keeps legacy condition pair]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
    }
    else
        (*passed)++;

    buffer_flush(result);
    dyncfg_required_condition_payload(payload, "");
    code = dyncfg_health_cb(NULL, "health:alert:prototype:unittest-dyncfg-time-group-options",
                            DYNCFG_CMD_UPDATE, NULL, payload, NULL, NULL, result,
                            HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != HTTP_RESP_BAD_REQUEST ||
       (!strstr(buffer_tostring(result), "time_group_condition") &&
        !strstr(buffer_tostring(result), "time_group_value"))) {
        fprintf(stderr, "FAILED [DYNCFG UPDATE still requires an old or new condition]: code=%d response='%s'\n",
                code, buffer_tostring(result));
        failed++;
    }
    else
        (*passed)++;

cleanup:
    if(added) {
        buffer_flush(result);
        code = dyncfg_health_cb(NULL, "health:alert:prototype:unittest-dyncfg-time-group-options",
                                DYNCFG_CMD_REMOVE, NULL, NULL, NULL, NULL, result,
                                HTTP_ACCESS_NONE, "unittest", NULL);
        if(code != HTTP_RESP_OK) {
            fprintf(stderr, "FAILED [DYNCFG condition test cleanup]: code=%d response='%s'\n",
                    code, buffer_tostring(result));
            failed++;
        }
    }

    if(initialized_prototypes) {
        health_dyncfg_unregister_all_prototypes();
        dictionary_destroy(health_globals.prototypes.dict);
        health_globals.prototypes.dict = NULL;
    }

    return failed;
}

static int test_dyncfg_rejects_invalid_time_group_options(int *passed) {
    static const char *invalid_values[] = {
        "{}", "[]", "1", "true", "null", "\"\\u0000>1\"", "\">\\u00001\"", "\">1\\u0000\"",
    };
    int failed = 0;

    for(size_t i = 0; i < sizeof(invalid_values) / sizeof(invalid_values[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);
        buffer_sprintf(payload,
                       "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                       "\"config\":{\"value\":{\"update_every\":1,\"database_lookup\":{"
                       "\"after\":-60,\"time_group\":\"percentage-of-time\","
                       "\"time_group_options\":%s}},\"match\":{\"on\":\"chart\"}}}]}",
                       invalid_values[i]);

        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                    payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        if(code != HTTP_RESP_BAD_REQUEST || !strstr(buffer_tostring(result), "time_group_options")) {
            fprintf(stderr,
                    "FAILED [dyncfg rejects invalid time_group_options=%s]: code=%d response='%s'\n",
                    invalid_values[i], code, buffer_tostring(result));
            failed++;
        }
        else
            (*passed)++;
    }

    return failed;
}

static int test_dyncfg_condition_file_round_trip(int *passed) {
    static const char *conditions[] = { "\">\\n1\"", "\">\\r\\n\\t 1\"", "\">\\t  1\"" };
    int failed = 0;
    health_init_prototypes();

    for(size_t i = 0; i < sizeof(conditions) / sizeof(conditions[0]); i++) {
        CLEAN_BUFFER *payload = buffer_create(0, NULL);
        CLEAN_BUFFER *result = buffer_create(0, NULL);
        buffer_sprintf(payload,
                       "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                       "\"config\":{\"value\":{\"update_every\":1,\"database_lookup\":{"
                       "\"after\":-60,\"time_group\":\"percentage-of-time\",\"time_group_options\":%s}},"
                       "\"match\":{\"on\":\"chart\"}}}]}", conditions[i]);
        int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                   payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
        if(code != HTTP_RESP_OK) {
            fprintf(stderr, "FAILED [condition whitespace export]: code=%d response='%s'\n",
                    code, buffer_tostring(result));
            failed++;
            continue;
        }

        const char *tmpdir = getenv("TMPDIR");
        if(!tmpdir || !*tmpdir)
            tmpdir = P_tmpdir;
        char filename[FILENAME_MAX + 1];
        snprintfz(filename, sizeof(filename), "%s/netdata-health-condition-XXXXXX", tmpdir);
        int fd = mkstemp(filename);
        if(fd == -1) {
            fprintf(stderr, "FAILED [condition whitespace fixture]: cannot create file\n");
            failed++;
            continue;
        }
        FILE *fp = fdopen(fd, "w");
        if(!fp) {
            close(fd);
            unlink(filename);
            fprintf(stderr, "FAILED [condition whitespace fixture]: cannot open file\n");
            failed++;
            continue;
        }
        int written = fputs(buffer_tostring(result), fp);
        int closed = fclose(fp);
        dictionary_flush(health_globals.prototypes.dict);
        bool loaded = written != EOF && closed == 0 && health_readfile(filename, NULL, false) == 1;
        RRD_ALERT_PROTOTYPE *ap = dictionary_get(health_globals.prototypes.dict, "unittest");
        if(!loaded || !ap || ap->config.time_group != RRDR_GROUPING_PERCENTAGE_OF_TIME ||
           ap->config.time_group_condition != ALERT_LOOKUP_TIME_GROUP_CONDITION_GREATER ||
           ap->config.time_group_value != 1 || !ap->config.time_group_options ||
           strcmp(string2str(ap->config.time_group_options), "> 1") != 0) {
            fprintf(stderr, "FAILED [condition whitespace file re-import]: condition %zu changed\n", i);
            failed++;
        }
        else
            (*passed)++;
        dictionary_flush(health_globals.prototypes.dict);
        unlink(filename);
    }
    return failed;
}

// The written condition is trimmed before it is stored, and the trim must
// not put a ceiling on how long it may be: a condition padded past a fixed
// buffer used to come back empty, and the alert then ran the legacy
// condition/value pair instead of what its author wrote.
static int test_dyncfg_long_condition_is_not_truncated(int *passed) {
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);

    // padding wide enough that any fixed buffer would have to cut it
    char padding[512];
    memset(padding, ' ', sizeof(padding) - 1);
    padding[sizeof(padding) - 1] = '\0';

    buffer_sprintf(payload,
                   "{\"format_version\":1,\"rules\":[{\"enabled\":true,\"type\":\"instance\","
                   "\"config\":{\"value\":{\"update_every\":1,\"database_lookup\":{"
                   "\"after\":-60,\"time_group\":\"percentage-of-time\","
                   "\"time_group_condition\":\">=\",\"time_group_value\":1,"
                   "\"time_group_options\":\"%s>=1%s\"}},"
                   "\"match\":{\"on\":\"chart\"}}}]}",
                   padding, padding);

    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_USERCONFIG, "unittest",
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, NULL, NULL);
    if(code != HTTP_RESP_OK) {
        fprintf(stderr, "FAILED [a long padded condition]: export failed with code=%d response='%s'\n",
                code, buffer_tostring(result));
        return 1;
    }

    if(!strstr(buffer_tostring(result), "lookup: percentage-of-time(>=1) -1m")) {
        fprintf(stderr, "FAILED [a long padded condition]: the exported config does not carry "
                        "'lookup: percentage-of-time(>=1) -1m':\n%s\n", buffer_tostring(result));
        return 1;
    }

    (*passed)++;
    return 0;
}

// ---------------------------------------------------------------------------------------------------------------------
// /api/v1/alarms, /api/v1/alarms_values and the silencers list must be valid JSON whatever text an alert, a child's
// hostname or a silencer carries, and every string must read back as the stored value.

#define UNITTEST_JSON_AWKWARD "q\"b\\s</>&'t\tn\nu\xc3\xa9"

static const char *unittest_json_string(json_object *obj, const char *key) {
    json_object *v;
    if(!obj || !json_object_object_get_ex(obj, key, &v) || !json_object_is_type(v, json_type_string))
        return NULL;
    return json_object_get_string(v);
}

static int unittest_json_check_string(json_object *obj, const char *where, const char *key, const char *expected) {
    const char *got = unittest_json_string(obj, key);
    if(!got || strcmp(got, expected) != 0) {
        fprintf(stderr, "FAILED [%s]: '%s' is '%s', expected '%s'\n", where, key, got ? got : "(missing)", expected);
        return 1;
    }
    return 0;
}

static int unittest_json_check_type(json_object *obj, const char *where, const char *key, json_type type) {
    json_object *v;
    if(!json_object_object_get_ex(obj, key, &v) || json_object_get_type(v) != type) {
        fprintf(stderr, "FAILED [%s]: '%s' is not a %s\n", where, key, json_type_to_name(type));
        return 1;
    }
    return 0;
}

static void unittest_alarms_json_payload(BUFFER *wb, const char *chart) {
    buffer_flush(wb);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_uint64(wb, "format_version", 1);
    buffer_json_member_add_array(wb, "rules");
    {
        buffer_json_add_array_item_object(wb);
        buffer_json_member_add_boolean(wb, "enabled", true);
        buffer_json_member_add_string(wb, "type", "instance");
        buffer_json_member_add_object(wb, "config");
        {
            buffer_json_member_add_string(wb, "summary", UNITTEST_JSON_AWKWARD);
            buffer_json_member_add_string(wb, "info", UNITTEST_JSON_AWKWARD);
            buffer_json_member_add_string(wb, "type", UNITTEST_JSON_AWKWARD);
            buffer_json_member_add_string(wb, "component", UNITTEST_JSON_AWKWARD);
            buffer_json_member_add_string(wb, "classification", UNITTEST_JSON_AWKWARD);

            buffer_json_member_add_object(wb, "match");
            buffer_json_member_add_string(wb, "on", chart);
            buffer_json_member_add_string(wb, "host_labels", "*");
            buffer_json_member_add_string(wb, "instance_labels", "*");
            buffer_json_object_close(wb);

            buffer_json_member_add_object(wb, "value");
            {
                buffer_json_member_add_object(wb, "database_lookup");
                buffer_json_member_add_int64(wb, "after", -60);
                buffer_json_member_add_int64(wb, "before", 0);
                buffer_json_member_add_string(wb, "time_group", "average");
                buffer_json_member_add_string(wb, "dims_group", "sum");
                buffer_json_member_add_string(wb, "data_source", "samples");
                buffer_json_member_add_array(wb, "options");
                buffer_json_array_close(wb);
                buffer_json_member_add_string(wb, "dimensions", "*");
                buffer_json_object_close(wb);
            }
            buffer_json_member_add_string(wb, "units", UNITTEST_JSON_AWKWARD);
            buffer_json_member_add_int64(wb, "update_every", 1);
            buffer_json_object_close(wb);

            buffer_json_member_add_object(wb, "conditions");
            buffer_json_member_add_string(wb, "warning_condition", "$this > 80");
            buffer_json_member_add_string(wb, "critical_condition", "");
            buffer_json_object_close(wb);

            buffer_json_member_add_object(wb, "action");
            buffer_json_member_add_string(wb, "recipient", UNITTEST_JSON_AWKWARD);
            buffer_json_object_close(wb);
        }
        buffer_json_object_close(wb); // config
        buffer_json_object_close(wb); // rule
    }
    buffer_json_array_close(wb);
    buffer_json_finalize(wb);
}

static int test_alarms_json_escapes_alert_text(int *passed) {
    static const char *name = "unittest-alarms\"json\\<&>\xc3\xa9";
    static const char *chart_type = "unittest_alarms_json";
    static const char *chart_id = "c1";

    if(!localhost) {
        fprintf(stderr, "FAILED [alarms json]: no localhost\n");
        return 1;
    }

    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    char dyncfg_id[256];
    char chart[256];
    snprintfz(chart, sizeof(chart), "%s.%s", chart_type, chart_id);
    snprintfz(dyncfg_id, sizeof(dyncfg_id), "health:alert:prototype:%s", name);

    // linking an alert writes a health log entry, so the health log allocator must exist; this also creates
    // the prototypes dictionary (idempotent)
    health_plugin_init();

    int failed = 0;
    bool added = false;

    unittest_alarms_json_payload(payload, chart);
    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, name,
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [alarms json]: DYNCFG ADD code=%d response='%s'\n", code, buffer_tostring(result));
        failed++;
        goto cleanup;
    }
    added = true;

    RRDSET *st = rrdset_create_localhost(chart_type, chart_id, NULL, "family", "unittest.alarms_json", "title",
                                         "units", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrddim_set_by_pointer(st, rd, 1);
    rrdset_done(st);
    health_prototype_alerts_for_rrdset_incrementally(st);

    // what the serializers must reproduce: the stored values
    char key[1024] = "", alert_name[512] = "", summary[512] = "", info[512] = "", units[512] = "";
    char recipient[512] = "", classification[512] = "", component[512] = "", type[512] = "", warn[512] = "";
    RRDCALC *rc;
    foreach_rrdcalc_in_rrdhost_read(localhost, rc) {
        if(rc->rrdset != st)
            continue;

        CLEAN_STRING *s = NULL, *i = NULL;
        rrdcalc_runtime_strings_acquire(rc, &s, &i);
        snprintfz(key, sizeof(key), "%s.%s", rrdcalc_chart_name(rc), rrdcalc_name(rc));
        strncpyz(alert_name, rrdcalc_name(rc), sizeof(alert_name) - 1);
        strncpyz(summary, string2str(s), sizeof(summary) - 1);
        strncpyz(info, string2str(i), sizeof(info) - 1);
        strncpyz(units, rrdcalc_units(rc), sizeof(units) - 1);
        strncpyz(recipient, rrdcalc_recipient(rc), sizeof(recipient) - 1);
        strncpyz(classification, rrdcalc_classification(rc), sizeof(classification) - 1);
        strncpyz(component, rrdcalc_component(rc), sizeof(component) - 1);
        strncpyz(type, rrdcalc_type(rc), sizeof(type) - 1);
        strncpyz(warn, expression_source(rc->config.warning), sizeof(warn) - 1);
    }
    foreach_rrdcalc_in_rrdhost_done(rc);

    if(!*key) {
        fprintf(stderr, "FAILED [alarms json]: the alert was not linked to %s\n", chart);
        failed++;
        goto cleanup_chart;
    }

    // the test is only meaningful if the awkward characters survived into the stored values
    if(!strchr(alert_name, '"') || !strchr(summary, '"') || !strchr(summary, '\\') || !strchr(info, '\n')) {
        fprintf(stderr, "FAILED [alarms json]: stored values lost the characters under test: name='%s' summary='%s'\n",
                alert_name, summary);
        failed++;
        goto cleanup_chart;
    }

    STRING *saved_hostname = localhost->hostname;
    localhost->hostname = string_strdupz(UNITTEST_JSON_AWKWARD);

    for(size_t v = 0; v < 2; v++) {
        const char *where = v ? "alarms_values json" : "alarms json";
        buffer_flush(wb);
        if(v)
            health_alarms_values2json(localhost, wb, 1);
        else
            health_alarms2json(localhost, wb, 1);

        json_object *root = json_tokener_parse(buffer_tostring(wb));
        if(!root) {
            fprintf(stderr, "FAILED [%s]: output is not valid JSON:\n%s\n", where, buffer_tostring(wb));
            failed++;
            continue;
        }

        int errors = unittest_json_check_string(root, where, "hostname", UNITTEST_JSON_AWKWARD);

        json_object *alarms = NULL, *alert = NULL;
        if(!json_object_object_get_ex(root, "alarms", &alarms) || !json_object_object_get_ex(alarms, key, &alert)) {
            fprintf(stderr, "FAILED [%s]: no alarms member '%s'\n", where, key);
            errors++;
        }
        else if(v) {
            errors += unittest_json_check_type(alert, where, "id", json_type_int);
            errors += unittest_json_check_type(alert, where, "status", json_type_string);
        }
        else {
            errors += unittest_json_check_string(alert, where, "name", alert_name);
            errors += unittest_json_check_string(alert, where, "chart", chart);
            errors += unittest_json_check_string(alert, where, "summary", summary);
            errors += unittest_json_check_string(alert, where, "info", info);
            errors += unittest_json_check_string(alert, where, "units", units);
            errors += unittest_json_check_string(alert, where, "recipient", recipient);
            errors += unittest_json_check_string(alert, where, "class", classification);
            errors += unittest_json_check_string(alert, where, "component", component);
            errors += unittest_json_check_string(alert, where, "type", type);
            errors += unittest_json_check_string(alert, where, "warn", warn);
            errors += unittest_json_check_string(alert, where, "warn", "$this > 80");

            // member types that clients rely on, including the three that have always been strings
            errors += unittest_json_check_type(alert, where, "id", json_type_int);
            errors += unittest_json_check_type(alert, where, "active", json_type_boolean);
            errors += unittest_json_check_type(alert, where, "update_every", json_type_int);
            errors += unittest_json_check_type(alert, where, "delay_multiplier", json_type_double);
            errors += unittest_json_check_type(alert, where, "warn_repeat_every", json_type_string);
            errors += unittest_json_check_type(alert, where, "crit_repeat_every", json_type_string);
            errors += unittest_json_check_type(alert, where, "last_repeat", json_type_string);
            errors += unittest_json_check_type(alert, where, "green", json_type_null);
            errors += unittest_json_check_type(alert, where, "lookup_options", json_type_string);
        }

        json_object_put(root);

        if(errors)
            failed++;
        else
            (*passed)++;
    }

    string_freez(localhost->hostname);
    localhost->hostname = saved_hostname;

cleanup_chart:
    rrdcalc_unlink_and_delete_all_rrdset_alerts(st);
    rrdset_is_obsolete___safe_from_collector_thread(st);

cleanup:
    if(added) {
        buffer_flush(result);
        code = dyncfg_health_cb(NULL, dyncfg_id, DYNCFG_CMD_REMOVE, NULL, NULL, NULL, NULL, result,
                                HTTP_ACCESS_NONE, "unittest", NULL);
        if(code != HTTP_RESP_OK) {
            fprintf(stderr, "FAILED [alarms json cleanup]: code=%d response='%s'\n", code, buffer_tostring(result));
            failed++;
        }
    }

    return failed;
}

// a new alert may need its id from the database; that lookup must not keep alert walkers out
// (the 3600 s rw-spinlock deadlock: /api/v1/info waiting behind HEALTH in SQLite I/O)
static struct {
    RRDHOST *host;
    ND_THREAD *walker;
    size_t lookups;
    bool walker_started;
    bool walk_done;
    bool walk_done_during_lookup;
} alarm_id_probe;

static int alarm_id_probe_walk_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused,
                                  void *data __maybe_unused) {
    return 0;
}

static void alarm_id_probe_walker(void *arg __maybe_unused) {
    dictionary_walkthrough_read(alarm_id_probe.host->rrdcalc_root_index, alarm_id_probe_walk_cb, NULL);
    __atomic_store_n(&alarm_id_probe.walk_done, true, __ATOMIC_RELEASE);
}

static void alarm_id_probe_hook(RRDHOST *host) {
    if(host != alarm_id_probe.host || alarm_id_probe.lookups++)
        return;

    alarm_id_probe.walker = nd_thread_create("HLTEST_WALK", NETDATA_THREAD_OPTION_DONT_LOG, alarm_id_probe_walker, NULL);
    if(!alarm_id_probe.walker)
        return;
    alarm_id_probe.walker_started = true;

    // a walker that is not blocked finishes at once; the limit only bounds a blocked one
    usec_t started = now_monotonic_usec();
    while(!__atomic_load_n(&alarm_id_probe.walk_done, __ATOMIC_ACQUIRE) &&
          now_monotonic_usec() - started < 10 * USEC_PER_SEC)
        sleep_usec(USEC_PER_MS);

    alarm_id_probe.walk_done_during_lookup = __atomic_load_n(&alarm_id_probe.walk_done, __ATOMIC_ACQUIRE);
}

static int test_alarm_id_lookup_does_not_block_alert_walkers(int *passed) {
    static const char *name = "unittest_alarm_id_lookup";
    static const char *chart_type = "unittest_alarm_id_lookup";
    char chart_id[64];
    char chart[256];
    char dyncfg_id[256];

    if(!localhost) {
        fprintf(stderr, "FAILED [alarm id lookup]: no localhost\n");
        return 1;
    }

    // a chart id never seen before, so the alert misses the in-memory health log and goes to the database
    snprintfz(chart_id, sizeof(chart_id), "c%"PRIu64, (uint64_t)now_realtime_usec());
    snprintfz(chart, sizeof(chart), "%s.%s", chart_type, chart_id);
    snprintfz(dyncfg_id, sizeof(dyncfg_id), "health:alert:prototype:%s", name);

    health_plugin_init();

    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);
    int failed = 0;

    unittest_alarms_json_payload(payload, chart);
    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, name,
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [alarm id lookup]: DYNCFG ADD code=%d response='%s'\n", code, buffer_tostring(result));
        return 1;
    }

    RRDSET *st = rrdset_create_localhost(chart_type, chart_id, NULL, "family", "unittest.alarm_id_lookup", "title",
                                         "units", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrddim_set_by_pointer(st, rd, 1);
    rrdset_done(st);

    memset(&alarm_id_probe, 0, sizeof(alarm_id_probe));
    alarm_id_probe.host = localhost;
    __atomic_store_n(&sql_get_alarm_id_test_hook, alarm_id_probe_hook, __ATOMIC_RELEASE);
    health_prototype_alerts_for_rrdset_incrementally(st);
    __atomic_store_n(&sql_get_alarm_id_test_hook, NULL, __ATOMIC_RELEASE);

    // the alert is linked by now, so the walker is no longer blocked either way
    if(alarm_id_probe.walker)
        nd_thread_join(alarm_id_probe.walker);

    uint32_t alarm_id = 0;
    RRDCALC *rc;
    foreach_rrdcalc_in_rrdhost_read(localhost, rc) {
        if(rc->rrdset == st)
            alarm_id = rc->id;
    }
    foreach_rrdcalc_in_rrdhost_done(rc);

    if(alarm_id_probe.lookups != 1) {
        fprintf(stderr, "FAILED [alarm id lookup]: the alert looked up its id in the database %zu times, expected 1\n",
                alarm_id_probe.lookups);
        failed++;
    }
    else if(!alarm_id_probe.walker_started) {
        fprintf(stderr, "FAILED [alarm id lookup]: cannot start the walker thread\n");
        failed++;
    }
    else if(!alarm_id_probe.walk_done_during_lookup) {
        fprintf(stderr, "FAILED [alarm id lookup]: an alert walker was blocked during the database lookup\n");
        failed++;
    }
    else if(!alarm_id) {
        fprintf(stderr, "FAILED [alarm id lookup]: the alert was not linked to %s with an id\n", chart);
        failed++;
    }
    else
        (*passed)++;

    rrdcalc_unlink_and_delete_all_rrdset_alerts(st);
    rrdset_is_obsolete___safe_from_collector_thread(st);

    buffer_flush(result);
    code = dyncfg_health_cb(NULL, dyncfg_id, DYNCFG_CMD_REMOVE, NULL, NULL, NULL, NULL, result,
                            HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != HTTP_RESP_OK) {
        fprintf(stderr, "FAILED [alarm id lookup cleanup]: code=%d response='%s'\n", code, buffer_tostring(result));
        failed++;
    }

    return failed;
}

// ---------------------------------------------------------------------------------------------------------------------
// the obsolete charts cleanup and the alerts of the charts it frees

void run_maintenace(void);

#define CLEANUP_TEST_NAME "unittest_chart_cleanup"
#define CLEANUP_TEST_CHART CLEANUP_TEST_NAME ".c1"

#define cleanup_test_check(condition) do {                                          \
        if(!(condition)) {                                                          \
            fprintf(stderr, "FAILED [%s:%d]: %s\n", __FUNCTION__, __LINE__, #condition); \
            failed++;                                                               \
        }                                                                           \
    } while(0)

static RRDSET *cleanup_test_chart(const char *id) {
    RRDSET *st = rrdset_create_localhost(CLEANUP_TEST_NAME, id, NULL, "family", "unittest.chart_cleanup", "title",
                                         "units", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrddim_set_by_pointer(st, rd, 1);
    rrdset_done(st);
    return st;
}

static const DICTIONARY_ITEM *cleanup_test_alert_acquire(void) {
    // the key format of rrdcalc_key()
    return dictionary_get_and_acquire_item(localhost->rrdcalc_root_index, CLEANUP_TEST_NAME ",on[" CLEANUP_TEST_CHART "]");
}

// the chart the indexed alert belongs to, or NULL when there is no alert
static RRDSET *cleanup_test_alert_chart(void) {
    const DICTIONARY_ITEM *item = cleanup_test_alert_acquire();
    if(!item)
        return NULL;

    RRDSET *st = ((RRDCALC *)dictionary_acquired_item_value(item))->rrdset;
    dictionary_acquired_item_release(localhost->rrdcalc_root_index, item);
    return st;
}

static bool cleanup_test_chart_exists(const char *id) {
    return dictionary_get(localhost->rrdset_root_index, id) != NULL;
}

static void cleanup_test_collect_garbage(void) {
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);
}

// sweep without waiting for the charts to stay idle
static void cleanup_test_sweep(void) {
    time_t saved = rrdset_free_obsolete_time_s;
    rrdset_free_obsolete_time_s = -10;
    run_maintenace();
    rrdset_free_obsolete_time_s = saved;
}

// a thread that walks the alerts of the host, as the health thread does, until it is released
static struct {
    bool inside;
    bool release;
    bool timed_out;
} cleanup_test_walker;

static int cleanup_test_walker_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused,
                                  void *data __maybe_unused) {
    __atomic_store_n(&cleanup_test_walker.inside, true, __ATOMIC_RELEASE);

    // the limit only bounds a main thread that waits for this walk
    usec_t started = now_monotonic_usec();
    while(!__atomic_load_n(&cleanup_test_walker.release, __ATOMIC_ACQUIRE)) {
        if(now_monotonic_usec() - started > 5 * USEC_PER_SEC) {
            __atomic_store_n(&cleanup_test_walker.timed_out, true, __ATOMIC_RELEASE);
            break;
        }
        sleep_usec(USEC_PER_MS);
    }
    return -1;
}

static void cleanup_test_walker_thread(void *arg __maybe_unused) {
    dictionary_walkthrough_read(localhost->rrdcalc_root_index, cleanup_test_walker_cb, NULL);
}

static void cleanup_test_walker_stop(ND_THREAD *thread) {
    __atomic_store_n(&cleanup_test_walker.release, true, __ATOMIC_RELEASE);
    if(thread)
        nd_thread_join(thread);
}

// needs at least one alert on localhost; returns NULL when the walk did not start
static ND_THREAD *cleanup_test_walker_start(void) {
    memset(&cleanup_test_walker, 0, sizeof(cleanup_test_walker));

    ND_THREAD *thread = nd_thread_create("HLTEST_WALK", NETDATA_THREAD_OPTION_DONT_LOG, cleanup_test_walker_thread, NULL);
    usec_t started = now_monotonic_usec();
    while(thread && !__atomic_load_n(&cleanup_test_walker.inside, __ATOMIC_ACQUIRE)) {
        if(now_monotonic_usec() - started > 5 * USEC_PER_SEC) {
            cleanup_test_walker_stop(thread);
            return NULL;
        }
        sleep_usec(USEC_PER_MS);
    }

    return thread;
}

static bool cleanup_test_walker_timed_out(void) {
    return __atomic_load_n(&cleanup_test_walker.timed_out, __ATOMIC_ACQUIRE);
}

// The name index shares the charts of the id index: a held name item lets the cleanup free the chart, because it does
// not count as a reference to its id, and keeps the chart from being destroyed until it is released.
static const DICTIONARY_ITEM *cleanup_test_delay_destruction(RRDSET *st) {
    return dictionary_get_and_acquire_item(localhost->rrdset_root_index_name, rrdset_name(st));
}

static void cleanup_test_allow_destruction(const DICTIONARY_ITEM *item) {
    if(item)
        dictionary_acquired_item_release(localhost->rrdset_root_index_name, item);
    cleanup_test_collect_garbage();
}

// a chart re-created with the same id gets its alerts while the old chart is not destroyed yet, and keeps them after
static int cleanup_test_recreated_chart_keeps_its_alerts(void) {
    int failed = 0;

    RRDSET *old = cleanup_test_chart("c1");
    health_prototype_alerts_for_rrdset_incrementally(old);
    cleanup_test_check(cleanup_test_alert_chart() == old);

    const DICTIONARY_ITEM *held = cleanup_test_delay_destruction(old);
    rrdset_is_obsolete___safe_from_collector_thread(old);
    cleanup_test_sweep();
    cleanup_test_check(held && !cleanup_test_chart_exists(CLEANUP_TEST_CHART));

    RRDSET *st = cleanup_test_chart("c1");
    cleanup_test_check(st != old);
    health_prototype_alerts_for_rrdset_incrementally(st);
    cleanup_test_check(cleanup_test_alert_chart() == st);

    cleanup_test_allow_destruction(held);
    cleanup_test_check(cleanup_test_alert_chart() == st);

    rrdset_free(st);
    cleanup_test_collect_garbage();
    cleanup_test_check(!cleanup_test_alert_chart());
    return failed;
}

// deleting an alert that is already deleted leaves alone the alert that took its key
static int cleanup_test_stale_alert_delete(void) {
    int failed = 0;

    RRDSET *st = cleanup_test_chart("c1");
    health_prototype_alerts_for_rrdset_incrementally(st);

    const DICTIONARY_ITEM *stale = cleanup_test_alert_acquire();
    cleanup_test_check(stale != NULL);

    rrdcalc_unlink_and_delete_all_rrdset_alerts(st);
    cleanup_test_check(!cleanup_test_alert_chart());
    health_prototype_alerts_for_rrdset_incrementally(st);
    cleanup_test_check(cleanup_test_alert_chart() == st);

    if(stale) {
        rrdcalc_unlink_and_delete(localhost, dictionary_acquired_item_value(stale), false);
        dictionary_acquired_item_release(localhost->rrdcalc_root_index, stale);
    }
    cleanup_test_check(cleanup_test_alert_chart() == st);

    rrdset_free(st);
    cleanup_test_collect_garbage();
    return failed;
}

// a chart the cleanup is freeing accepts no new alerts
static int cleanup_test_committed_chart_refuses_alerts(void) {
    int failed = 0;

    RRDSET *st = cleanup_test_chart("c1");
    rrdset_flag_set(st, RRDSET_FLAG_DELETE_COMMITTED);
    size_t transitions = __atomic_load_n(&localhost->health_transitions, __ATOMIC_RELAXED);

    health_prototype_alerts_for_rrdset_incrementally(st);
    cleanup_test_check(!cleanup_test_alert_chart());
    cleanup_test_check(!st->alerts.base);
    cleanup_test_check(__atomic_load_n(&localhost->health_transitions, __ATOMIC_RELAXED) == transitions);

    rrdset_free(st);
    cleanup_test_collect_garbage();
    return failed;
}

// a chart the cleanup left for later is still complete and can be collected again
static int cleanup_test_chart_is_intact(const char *id) {
    int failed = 0;

    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(localhost->rrdset_root_index, id);
    cleanup_test_check(item != NULL);
    if(!item)
        return failed;

    RRDSET *st = dictionary_acquired_item_value(item);
    cleanup_test_check(!rrdset_flag_check(st, RRDSET_FLAG_DELETE_COMMITTED));
    cleanup_test_check(dictionary_get(st->rrddim_root_index, "d1") != NULL);

    bool unlocked = spinlock_trylock(&st->destroy_lock);
    cleanup_test_check(unlocked);
    if(unlocked)
        spinlock_unlock(&st->destroy_lock);

    dictionary_acquired_item_release(localhost->rrdset_root_index, item);
    return failed;
}

// the cleanup does not wait for a walk of the alerts: it leaves the charts as they are and frees them later
static int cleanup_test_sweep_does_not_wait_for_alerts(void) {
    int failed = 0;

    RRDSET *st = cleanup_test_chart("c1");
    RRDSET *no_alerts = cleanup_test_chart("c2");
    health_prototype_alerts_for_rrdset_incrementally(st);
    cleanup_test_check(cleanup_test_alert_chart() == st);

    rrdset_is_obsolete___safe_from_collector_thread(st);
    rrdset_is_obsolete___safe_from_collector_thread(no_alerts);

    ND_THREAD *walker = cleanup_test_walker_start();
    cleanup_test_check(walker != NULL);
    if(walker) {
        cleanup_test_sweep();
        cleanup_test_check(!cleanup_test_walker_timed_out());

        failed += cleanup_test_chart_is_intact(CLEANUP_TEST_CHART);
        failed += cleanup_test_chart_is_intact(CLEANUP_TEST_NAME ".c2");
        cleanup_test_check(cleanup_test_alert_chart() == st);
        cleanup_test_check(rrdhost_flag_check(localhost, RRDHOST_FLAG_PENDING_OBSOLETE_CHARTS));
        cleanup_test_walker_stop(walker);
    }

    cleanup_test_sweep();
    cleanup_test_check(!cleanup_test_chart_exists(CLEANUP_TEST_CHART));
    cleanup_test_check(!cleanup_test_chart_exists(CLEANUP_TEST_NAME ".c2"));
    cleanup_test_check(!cleanup_test_alert_chart());
    return failed;
}

// destroying a chart the cleanup freed does not wait for a walk of the alerts, even under the chart index lock
static int cleanup_test_destruction_does_not_wait_for_alerts(void) {
    int failed = 0;

    RRDSET *old = cleanup_test_chart("c1");
    health_prototype_alerts_for_rrdset_incrementally(old);
    const DICTIONARY_ITEM *held = cleanup_test_delay_destruction(old);
    rrdset_is_obsolete___safe_from_collector_thread(old);
    cleanup_test_sweep();
    cleanup_test_check(held && !cleanup_test_chart_exists(CLEANUP_TEST_CHART));

    // the walker needs an alert to stop at
    RRDSET *st = cleanup_test_chart("c1");
    health_prototype_alerts_for_rrdset_incrementally(st);

    ND_THREAD *walker = cleanup_test_walker_start();
    cleanup_test_check(walker != NULL);
    cleanup_test_allow_destruction(held);
    if(walker) {
        cleanup_test_check(!cleanup_test_walker_timed_out());
        cleanup_test_walker_stop(walker);
    }

    rrdset_free(st);
    cleanup_test_collect_garbage();
    return failed;
}

// a chart freed without the cleanup still deletes its alerts, with one transition each
static int cleanup_test_direct_free_deletes_alerts(void) {
    int failed = 0;

    RRDSET *st = cleanup_test_chart("c1");
    health_prototype_alerts_for_rrdset_incrementally(st);
    cleanup_test_check(cleanup_test_alert_chart() == st);

    size_t transitions = __atomic_load_n(&localhost->health_transitions, __ATOMIC_RELAXED);
    rrdset_free(st);
    cleanup_test_collect_garbage();
    cleanup_test_check(!cleanup_test_alert_chart());
    cleanup_test_check(__atomic_load_n(&localhost->health_transitions, __ATOMIC_RELAXED) == transitions + 1);
    return failed;
}

static int test_chart_cleanup_alerts(int *passed) {
    static int (*const tests[])(void) = {
        cleanup_test_recreated_chart_keeps_its_alerts,
        cleanup_test_stale_alert_delete,
        cleanup_test_committed_chart_refuses_alerts,
        cleanup_test_sweep_does_not_wait_for_alerts,
        cleanup_test_destruction_does_not_wait_for_alerts,
        cleanup_test_direct_free_deletes_alerts,
    };

    if(!localhost) {
        fprintf(stderr, "FAILED [chart cleanup]: no localhost\n");
        return 1;
    }

    health_plugin_init();

    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    CLEAN_BUFFER *result = buffer_create(0, NULL);

    unittest_alarms_json_payload(payload, CLEANUP_TEST_CHART);
    int code = dyncfg_health_cb(NULL, "health:alert:prototype", DYNCFG_CMD_ADD, CLEANUP_TEST_NAME,
                                payload, NULL, NULL, result, HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != DYNCFG_RESP_ACCEPTED) {
        fprintf(stderr, "FAILED [chart cleanup]: DYNCFG ADD code=%d response='%s'\n", code, buffer_tostring(result));
        return 1;
    }

    int failed = 0;
    for(size_t i = 0; i < _countof(tests); i++) {
        int errors = tests[i]();
        if(errors)
            failed += errors;
        else
            (*passed)++;
    }

    buffer_flush(result);
    code = dyncfg_health_cb(NULL, "health:alert:prototype:" CLEANUP_TEST_NAME, DYNCFG_CMD_REMOVE, NULL, NULL, NULL,
                            NULL, result, HTTP_ACCESS_NONE, "unittest", NULL);
    if(code != HTTP_RESP_OK) {
        fprintf(stderr, "FAILED [chart cleanup]: DYNCFG REMOVE code=%d response='%s'\n", code, buffer_tostring(result));
        failed++;
    }

    return failed;
}

// the silencers list is also the silencers file: what is saved must load back unchanged
static int test_silencers_json_round_trip(int *passed) {
    static const char *selectors[][2] = {
        { HEALTH_ALARM_KEY, "a\"l\\a<r>m&\xc3\xa9 *x" },
        { HEALTH_CHART_KEY, "c\"h\\a\trt" },
        { HEALTH_CONTEXT_KEY, "co\"nt\\ext" },
        { HEALTH_HOST_KEY, "h\"o\\st" },
    };

    int failed = 0;
    SILENCERS *saved_silencers = silencers;
    STRING *saved_filename = health_globals.config.silencers_filename;

    const char *tmpdir = getenv("TMPDIR");
    if(!tmpdir || !*tmpdir)
        tmpdir = P_tmpdir;
    char filename[FILENAME_MAX + 1];
    snprintfz(filename, sizeof(filename), "%s/netdata-silencers-XXXXXX", tmpdir);
    int fd = mkstemp(filename);
    if(fd == -1) {
        fprintf(stderr, "FAILED [silencers json]: cannot create a file in '%s'\n", tmpdir);
        return 1;
    }
    close(fd);
    health_globals.config.silencers_filename = string_strdupz(filename);

    CLEAN_BUFFER *saved = buffer_create(0, NULL);
    CLEAN_BUFFER *loaded = buffer_create(0, NULL);

    health_initialize_global_silencers();
    SILENCER *s = NULL;
    for(size_t i = 0; i < _countof(selectors); i++) {
        char key[64], value[256];
        strncpyz(key, selectors[i][0], sizeof(key) - 1);
        strncpyz(value, selectors[i][1], sizeof(value) - 1);
        s = health_silencers_addparam(s, key, value);
    }
    health_silencers_add(s);
    silencers->stype = STYPE_SILENCE_NOTIFICATIONS;

    health_silencers2json(saved);
    json_object *root = json_tokener_parse(buffer_tostring(saved));
    json_object *list = NULL;
    if(!root || !json_object_object_get_ex(root, "silencers", &list) || json_object_array_length(list) != 1) {
        fprintf(stderr, "FAILED [silencers json]: the list is not valid JSON:\n%s\n", buffer_tostring(saved));
        failed++;
    }
    else {
        json_object *entry = json_object_array_get_idx(list, 0);
        int errors = 0;
        for(size_t i = 0; i < _countof(selectors); i++)
            errors += unittest_json_check_string(entry, "silencers json", selectors[i][0], selectors[i][1]);
        errors += unittest_json_check_string(root, "silencers json", "type", "SILENCE");
        if(errors)
            failed++;
        else
            (*passed)++;
    }
    if(root)
        json_object_put(root);

    // save, start over, load
    health_silencers2file(saved);
    struct stat st;
    if(stat(filename, &st) != 0 || (size_t)st.st_size != buffer_strlen(saved)) {
        fprintf(stderr, "FAILED [silencers file round trip]: '%s' was not written\n", filename);
        failed++;
    }
    free_silencers(silencers->silencers);
    freez(silencers);
    health_initialize_global_silencers();
    health_silencers_init();
    health_silencers2json(loaded);

    if(strcmp(buffer_tostring(saved), buffer_tostring(loaded)) != 0) {
        fprintf(stderr, "FAILED [silencers file round trip]: saved:\n%s\nloaded:\n%s\n",
                buffer_tostring(saved), buffer_tostring(loaded));
        failed++;
    }
    else
        (*passed)++;

    unlink(filename);
    free_silencers(silencers->silencers);
    freez(silencers);
    silencers = saved_silencers;
    string_freez(health_globals.config.silencers_filename);
    health_globals.config.silencers_filename = saved_filename;

    return failed;
}

int health_config_unittest(void) {
    int passed = 0;
    int failed = 0;

    // initialize time grouping before running tests
    time_grouping_init();

    fprintf(stderr, "\nStarting health config db lookup parser unit tests\n");
    fprintf(stderr, "===================================================\n\n");

    for(const db_lookup_test_case_t *test = test_cases; test->input != NULL; test++) {
        int errors = run_db_lookup_test(test);
        if(errors == 0) {
            passed++;
        }
        else {
            failed += errors;
        }
    }

    failed += test_db_lookup_frequency_boundaries(&passed);
    failed += test_db_lookup_condition_is_trimmed(&passed);
    failed += test_dyncfg_update_every_boundaries(&passed);
    failed += test_dyncfg_integer_destination_boundaries(&passed);
    failed += test_dyncfg_delay_multiplier_boundaries(&passed);
    failed += test_delay_parser_multiplier_boundaries(&passed);
    failed += test_delay_multiplier_runtime_boundaries(&passed);
    failed += test_prototype_rejects_non_finite_delay_multiplier(&passed);
    failed += test_prototype_rejects_non_positive_update_every(&passed);
    failed += test_prototype_rejects_missing_on(&passed);
    failed += test_prototype_without_on_matches_nothing(&passed);
    failed += test_dyncfg_rejects_empty_on(&passed);
    failed += test_dyncfg_rejection_keeps_detail_in_response(&passed);
    failed += test_dyncfg_exec_is_agent_local(&passed);
    failed += test_file_invalid_same_name_rule_is_skipped(&passed);
    failed += test_dyncfg_time_group_round_trip(&passed);
    failed += test_dyncfg_required_time_group_options(&passed);
    failed += test_dyncfg_rejects_invalid_time_group_options(&passed);
    failed += test_dyncfg_condition_file_round_trip(&passed);
    failed += test_dyncfg_long_condition_is_not_truncated(&passed);
    failed += test_alarms_json_escapes_alert_text(&passed);
    failed += test_alarm_id_lookup_does_not_block_alert_walkers(&passed);
    failed += test_chart_cleanup_alerts(&passed);
    failed += test_silencers_json_round_trip(&passed);
    failed += test_expression_rejects_leave_the_default(&passed);
    failed += test_expression_omitted_operand_defaults_to_zero(&passed);
    failed += test_expression_mixed_count_previous(&passed);

    // the same alert configuration, taken through the metadata database
    // instead of the parser - counted BEFORE the summary, or a failure here
    // is printed above a line claiming nothing failed
    failed += sql_alert_config_unittest();

    fprintf(stderr, "\n===================================================\n");
    fprintf(stderr, "Health config parser tests: %d passed, %d failed\n\n", passed, failed);

    return failed;
}
