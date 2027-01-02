// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "web/api/formatters/rrd2json.h"
#include "web/api/queries/query-internal.h"
#include "web/api/queries/query-memory-budget.h"
#include "daemon/pulse/pulse-daemon-memory.h"
#include "database/contexts/rrdcontext-internal.h"
#include "database/sqlite/sqlite_db_migration.h"
#include "unit_test_bridge.h"
#ifdef OS_WINDOWS
#include "win_system-info.h"
#endif

#if defined(OS_LINUX)
#include "collectors/proc.plugin/plugin_proc.h"
#include "collectors/proc.plugin/proc_net_protocols.h"
#endif

// sanitize_command_argument_string() needs strlen(result) + 1 bytes; with less it returns false
// and leaves dst undefined, so dst is compared only after a successful call
static bool cmd_arg_sanitization_test(const char *src, const char *expected) {
    char dst[1024];
    size_t needed = strlen(expected) + 1;

    for (size_t dst_size = 0; dst_size <= needed + 1; dst_size++) {
        // no zero bytes left over from a previous call, so an unterminated dst cannot pass by accident
        memset(dst, 'Z', sizeof(dst));

        bool ok = sanitize_command_argument_string(dst, src, dst_size);
        bool want_ok = dst_size >= needed;

        if (ok != want_ok) {
            fprintf(stderr, "src >>>%s<<<, dst_size %zu: returned %s, expected %s\n",
                    src, dst_size, ok ? "true" : "false", want_ok ? "true" : "false");
            return false;
        }

        if (ok && strcmp(expected, dst) != 0) {
            // bounded: a broken function may return true without terminating dst
            fprintf(stderr, "src >>>%s<<<, dst_size %zu: expected >>>%s<<<, got >>>%.*s<<<\n",
                    src, dst_size, expected, (int)dst_size, dst);
            return false;
        }
    }

    return true;
}

int command_argument_sanitization_tests(void) {
    static const struct {
        const char *src;
        const char *expected;
    } tests[] = {
        { "'",           "'\\''" },
        { "''",          "'\\'''\\''" },
        { "'a",          "'\\''a" },
        { "a'",          "a'\\''" },
        { "--foo'a'''b", "foo'\\''a'\\'''\\'''\\''b" },

        // alarm-notify.sh builds variable names from the recipient roles it receives; it relies on
        // backticks becoming quotes and '$' becoming '_' here, so that nothing in them is ever expanded
        { "a`id`b",      "a'\\''id'\\''b" },
        { "a$(id)b",     "a_(id)b" },
        { "x[$(id)]",    "x[_(id)]" },
        { "${HOME}",     "_{HOME}" },
    };

    for (size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        if (!cmd_arg_sanitization_test(tests[i].src, tests[i].expected))
            return 1;
    }

    fprintf(stderr, "command argument sanitization tests passed\n");
    return 0;
}

static int check_number_printing(void) {
    struct {
        NETDATA_DOUBLE n;
        const char *correct;
    } values[] = {
            { .n = 0, .correct = "0" },
            { .n = 0.0000001,   .correct = "0.0000001" },
            { .n = 0.00000009,  .correct = "0.0000001" },
            { .n = 0.000000001, .correct = "0" },
            { .n = 99.99999999999999999, .correct = "100" },
            { .n = -99.99999999999999999, .correct = "-100" },
            { .n = 123.4567899123456789, .correct = "123.4567899" },
            { .n = 123.4567890123456789, .correct = "123.456789" },
            { .n = 123.4567800123456789, .correct = "123.45678" },
            { .n = 123.4567000123456789, .correct = "123.4567" },
            { .n = 123.4560000123456789, .correct = "123.456" },
            { .n = 123.4500000123456789, .correct = "123.45" },
            { .n = 123.4000000123456789, .correct = "123.4" },
            { .n = 123.0000000123456789, .correct = "123" },
            { .n = 123.0000000923456789, .correct = "123.0000001" },
            { .n = 4294967295.123456789, .correct = "4294967295.123457" },
            { .n = 8294967295.123456789, .correct = "8294967295.123457" },
            { .n = 1.000000000000002e+19, .correct = "1.000000000000001998e+19" },
            { .n = 9.2233720368547676e+18, .correct = "9.223372036854767584e+18" },
            { .n = 18446744073709541376.0, .correct = "1.84467440737095424e+19" },
            { .n = 18446744073709551616.0, .correct = "1.844674407370955136e+19" },
            { .n = 12318446744073710600192.0, .correct = "1.231844674407371008e+22" },
            { .n = 1677721499999999885312.0, .correct = "1.677721499999999872e+21" },
            { .n = -1677721499999999885312.0, .correct = "-1.677721499999999872e+21" },
            { .n = -1.677721499999999885312e40, .correct = "-1.677721499999999872e+40" },
            { .n = -16777214999999997337621690403742592008192.0, .correct = "-1.677721499999999616e+40" },
            { .n = 9999.9999999, .correct = "9999.9999999" },
            { .n = -9999.9999999, .correct = "-9999.9999999" },
            { .n = 0, .correct = NULL },
    };

    char netdata[512 + 2], system[512 + 2];
    int i, failed = 0;
    for(i = 0; values[i].correct ; i++) {
        print_netdata_double(netdata, values[i].n);
        snprintfz(system, sizeof(system) - 1, "%0.12" NETDATA_DOUBLE_MODIFIER, (NETDATA_DOUBLE)values[i].n);

        int ok = 1;
        if(strcmp(netdata, values[i].correct) != 0) {
            ok = 0;
            failed++;
        }

        NETDATA_DOUBLE parsed_netdata = str2ndd(netdata, NULL);
        NETDATA_DOUBLE parsed_system = strtondd(netdata, NULL);

        if(parsed_system != parsed_netdata)
            failed++;

        fprintf(stderr, "[%d]. '%s' (system) printed as '%s' (netdata): PRINT %s, "
                        "PARSED %0.12" NETDATA_DOUBLE_MODIFIER " (system), %0.12" NETDATA_DOUBLE_MODIFIER " (netdata): %s\n",
                        i,
                        system, netdata, ok?"OK":"FAILED",
                        parsed_system, parsed_netdata,
                        parsed_netdata == parsed_system ? "OK" : "FAILED");
    }

    if(failed) return 1;
    return 0;
}

static int check_rrdcalc_comparisons(void) {
    RRDCALC_STATUS a, b;

    // make sure calloc() sets the status to UNINITIALIZED
    memset(&a, 0, sizeof(RRDCALC_STATUS));
    if(a != RRDCALC_STATUS_UNINITIALIZED) {
        fprintf(stderr, "%s is not zero.\n", rrdcalc_status2string(RRDCALC_STATUS_UNINITIALIZED));
        return 1;
    }

    a = RRDCALC_STATUS_REMOVED;
    b = RRDCALC_STATUS_UNDEFINED;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    a = RRDCALC_STATUS_UNDEFINED;
    b = RRDCALC_STATUS_UNINITIALIZED;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    a = RRDCALC_STATUS_UNINITIALIZED;
    b = RRDCALC_STATUS_CLEAR;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    a = RRDCALC_STATUS_CLEAR;
    b = RRDCALC_STATUS_RAISED;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    a = RRDCALC_STATUS_RAISED;
    b = RRDCALC_STATUS_WARNING;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    a = RRDCALC_STATUS_WARNING;
    b = RRDCALC_STATUS_CRITICAL;
    if(!(a < b)) {
        fprintf(stderr, "%s is not less than %s\n", rrdcalc_status2string(a), rrdcalc_status2string(b));
        return 1;
    }

    fprintf(stderr, "RRDCALC_STATUSes are sortable.\n");

    return 0;
}

int check_storage_number(NETDATA_DOUBLE n, int debug) {
    char buffer[100];
    uint32_t flags = SN_DEFAULT_FLAGS;

    storage_number s = pack_storage_number(n, flags);
    NETDATA_DOUBLE d = unpack_storage_number(s);

    if(!does_storage_number_exist(s)) {
        fprintf(stderr, "Exists flags missing for number " NETDATA_DOUBLE_FORMAT "!\n", n);
        return 5;
    }

    NETDATA_DOUBLE ddiff = d - n;
    NETDATA_DOUBLE dcdiff = ddiff * 100.0 / n;

    if(dcdiff < 0) dcdiff = -dcdiff;

    size_t len = (size_t)print_netdata_double(buffer, d);
    NETDATA_DOUBLE p = str2ndd(buffer, NULL);
    NETDATA_DOUBLE pdiff = n - p;
    NETDATA_DOUBLE pcdiff = pdiff * 100.0 / n;
    if(pcdiff < 0) pcdiff = -pcdiff;

    if(debug) {
        fprintf(stderr,
            NETDATA_DOUBLE_FORMAT
            " original\n" NETDATA_DOUBLE_FORMAT " packed and unpacked, (stored as 0x%08X, diff " NETDATA_DOUBLE_FORMAT
            ", " NETDATA_DOUBLE_FORMAT "%%)\n"
            "%s printed after unpacked (%zu bytes)\n" NETDATA_DOUBLE_FORMAT
            " re-parsed from printed (diff " NETDATA_DOUBLE_FORMAT ", " NETDATA_DOUBLE_FORMAT "%%)\n\n",
            n,
            d, s, ddiff, dcdiff,
            buffer, len,
            p, pdiff, pcdiff
        );
        if(len != strlen(buffer)) fprintf(stderr, "ERROR: printed number %s is reported to have length %zu but it has %zu\n", buffer, len, strlen(buffer));

        if(dcdiff > ACCURACY_LOSS_ACCEPTED_PERCENT)
            fprintf(stderr, "WARNING: packing number " NETDATA_DOUBLE_FORMAT " has accuracy loss " NETDATA_DOUBLE_FORMAT " %%\n", n, dcdiff);

        if(pcdiff > ACCURACY_LOSS_ACCEPTED_PERCENT)
            fprintf(stderr, "WARNING: re-parsing the packed, unpacked and printed number " NETDATA_DOUBLE_FORMAT
                " has accuracy loss " NETDATA_DOUBLE_FORMAT " %%\n", n, pcdiff);
    }

    if(len != strlen(buffer)) return 1;
    if(dcdiff > ACCURACY_LOSS_ACCEPTED_PERCENT) return 3;
    if(pcdiff > ACCURACY_LOSS_ACCEPTED_PERCENT) return 4;
    return 0;
}

static int check_storage_number_exists() {
    uint32_t flags = SN_DEFAULT_FLAGS;
    NETDATA_DOUBLE n = 0.0;

    storage_number s = pack_storage_number(n, flags);
    NETDATA_DOUBLE d = unpack_storage_number(s);

    if(n != d) {
        fprintf(stderr, "Wrong number returned. Expected " NETDATA_DOUBLE_FORMAT ", returned " NETDATA_DOUBLE_FORMAT "!\n", n, d);
        return 1;
    }

    return 0;
}

int unit_test_storage() {
    if(check_storage_number_exists()) return 1;

    NETDATA_DOUBLE storage_number_positive_min = unpack_storage_number(STORAGE_NUMBER_POSITIVE_MIN_RAW);
    NETDATA_DOUBLE storage_number_negative_max = unpack_storage_number(STORAGE_NUMBER_NEGATIVE_MAX_RAW);

    NETDATA_DOUBLE c, a = 0;
    int i, j, g;

    for(g = -1; g <= 1 ; g++) {
        a = 0;

        if(!g) continue;

        for(j = 0; j < 9 ;j++) {
            a += 0.0000001;
            c = a * g;
            for(i = 0; i < 21 ;i++, c *= 10) {
                if(c > 0 && c < storage_number_positive_min) continue;
                if(c < 0 && c > storage_number_negative_max) continue;

                if(check_storage_number(c, 1)) return 1;
            }
        }
    }

    return 0;
}

int unit_test_str2ld() {
    char *values[] = {
            "1.2345678",
            "-35.6",
            "0.00123",
            "23842384234234.2",
            ".1",
            "1.2e-10",
            "18446744073709551616.0",
            "18446744073709551616123456789123456789123456789123456789123456789123456789123456789.0",
            "1.8446744073709551616123456789123456789123456789123456789123456789123456789123456789e+300",
            "9.",
            "9.e2",
            "1.2e",
            "1.2e+",
            "1.2e-",
            "1.2e0",
            "1.2e-0",
            "1.2e+0",
            "-1.2e+1",
            "-1.2e-1",
            "1.2e1",
            "1.2e400",
            "hello",
            "1wrong",
            "nan",
            "inf",
            NULL
    };

    int i;
    for(i = 0; values[i] ; i++) {
        char *e_mine = "hello", *e_sys = "world";
        NETDATA_DOUBLE mine = str2ndd(values[i], &e_mine);
        NETDATA_DOUBLE sys = strtondd(values[i], &e_sys);

        if(isnan(mine) || isnan(sys)) {
            if(!isnan(mine) || !isnan(sys)) {
                fprintf(stderr, "Value '%s' is parsed as %" NETDATA_DOUBLE_MODIFIER
                    ", but system believes it is %" NETDATA_DOUBLE_MODIFIER ".\n", values[i], mine, sys);
                return -1;
            }
        }
        else if(isinf(mine) || isinf(sys)) {
            // both infinite, with the same sign
            if(mine != sys) {
                fprintf(stderr, "Value '%s' is parsed as %" NETDATA_DOUBLE_MODIFIER
                    ", but system believes it is %" NETDATA_DOUBLE_MODIFIER ".\n", values[i], mine, sys);
                return -1;
            }
        }
        else if(mine != sys && ABS(mine-sys) > 0.000001) {
            fprintf(stderr, "Value '%s' is parsed as %" NETDATA_DOUBLE_MODIFIER
                ", but system believes it is %" NETDATA_DOUBLE_MODIFIER ", delta %" NETDATA_DOUBLE_MODIFIER ".\n", values[i], mine, sys, sys-mine);
            return -1;
        }

        if(e_mine != e_sys) {
            fprintf(stderr, "Value '%s' is parsed correctly, but endptr is not right (netdata returned %d, but system returned %d)\n",
                    values[i], (int)(e_mine - values[i]), (int)(e_sys - values[i]));
            return -1;
        }

        fprintf(stderr, "str2ndd() parsed value '%s' exactly the same way with strtold(), returned %" NETDATA_DOUBLE_MODIFIER
            " vs %" NETDATA_DOUBLE_MODIFIER "\n", values[i], mine, sys);
    }

    return 0;
}

int unit_test_buffer() {
    BUFFER *wb = buffer_create(1, NULL);
    char string[2048 + 1];
    char final[9000 + 1];
    int i;

    for(i = 0; i < 2048; i++)
        string[i] = (char)((i % 24) + 'a');
    string[2048] = '\0';

    const char *fmt = "string1: %s\nstring2: %s\nstring3: %s\nstring4: %s";
    buffer_sprintf(wb, fmt, string, string, string, string);
    snprintfz(final, sizeof(final) - 1, fmt, string, string, string, string);

    const char *s = buffer_tostring(wb);

    if(buffer_strlen(wb) != strlen(final) || strcmp(s, final) != 0) {
        fprintf(stderr, "\nbuffer_sprintf() is faulty.\n");
        fprintf(stderr, "\nstring  : %s (length %zu)\n", string, strlen(string));
        fprintf(stderr, "\nbuffer  : %s (length %zu)\n", s, buffer_strlen(wb));
        fprintf(stderr, "\nexpected: %s (length %zu)\n", final, strlen(final));
        buffer_free(wb);
        return -1;
    }

    fprintf(stderr, "buffer_sprintf() works as expected.\n");
    buffer_free(wb);
    return 0;
}

static int check_jsonwrap_v2_partial_data_trimming_case(RRDR_OPTIONS options, const char *expected) {
    RRDR r = {
        .partial_data_trimming = {
            .max_update_every = 10,
            .expected_after = 100,
            .trimmed_after = 101,
        },
    };

    BUFFER *wb = buffer_create(0, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    rrdr_json_wrapper_partial_data_trimming_v2(wb, &r, options);
    buffer_json_finalize(wb);

    const char *actual = buffer_tostring(wb);
    if(strcmp(actual, expected) != 0) {
        fprintf(stderr, "rrdr_json_wrapper_partial_data_trimming_v2() generated '%s', expected '%s'\n",
                actual, expected);
        buffer_free(wb);
        return 1;
    }

    buffer_free(wb);
    return 0;
}

static int test_jsonwrap_v2_partial_data_trimming_raw_metadata(void) {
    const char *expected =
        "{\"partial_data_trimming\":{\"max_update_every\":10,\"expected_after\":100,\"trimmed_after\":101}}";

    if(check_jsonwrap_v2_partial_data_trimming_case(0, "{}"))
        return 1;

    if(check_jsonwrap_v2_partial_data_trimming_case(RRDR_OPTION_DEBUG, expected))
        return 1;

    if(check_jsonwrap_v2_partial_data_trimming_case(RRDR_OPTION_RETURN_RAW, expected))
        return 1;

    if(check_jsonwrap_v2_partial_data_trimming_case(RRDR_OPTION_DEBUG | RRDR_OPTION_RETURN_RAW, expected))
        return 1;

    QUERY_TARGET qt = { 0 };
    qt.window.options = RRDR_OPTION_RETURN_RAW;
    if(!query_target_aggregatable(&qt)) {
        fprintf(stderr, "RRDR_OPTION_RETURN_RAW must keep query_target_aggregatable() true\n");
        return 1;
    }

    qt.window.options = 0;
    if(query_target_aggregatable(&qt)) {
        fprintf(stderr, "query_target_aggregatable() unexpectedly true without RRDR_OPTION_RETURN_RAW\n");
        return 1;
    }

    return 0;
}

int unit_test_static_threads() {
    struct netdata_static_thread *static_threads = static_threads_get();

    /*
     * make sure enough static threads have been registered
     */
    if (!static_threads) {
        fprintf(stderr, "empty static_threads array\n");
        return 1;
    }

    int n;
    for (n = 0; static_threads[n].start_routine != NULL; n++) {}

    if (n < 2) {
        fprintf(stderr, "only %d static threads registered", n);
        freez(static_threads);
        return 1;
    }

    /*
     * verify that each thread's start routine is unique.
     */
    for (int i = 0; i != n - 1; i++) {
        for (int j = i + 1; j != n; j++) {
            if (static_threads[i].start_routine != static_threads[j].start_routine)
                continue;

            fprintf(stderr, "Found duplicate threads with name: %s\n", static_threads[i].name);
            freez(static_threads);
            return 1;
        }
    }

    freez(static_threads);
    return 0;
}

// --------------------------------------------------------------------------------------------------------------------

struct feed_values {
        unsigned long long microseconds;
        collected_number value;
};

struct test {
    char name[100];
    char description[1024];

    int update_every;
    unsigned long long multiplier;
    unsigned long long divisor;
    RRD_ALGORITHM algorithm;

    unsigned long feed_entries;
    unsigned long result_entries;
    struct feed_values *feed;
    NETDATA_DOUBLE *results;

    collected_number *feed2;
    NETDATA_DOUBLE *results2;
};

// --------------------------------------------------------------------------------------------------------------------
// test1
// test absolute values stored

struct feed_values test1_feed[] = {
        { 0, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

NETDATA_DOUBLE test1_results[] = {
        20, 30, 40, 50, 60, 70, 80, 90, 100
};

struct test test1 = {
        "test1",            // name
        "test absolute values stored at exactly second boundaries",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_ABSOLUTE,    // algorithm
        10,                 // feed entries
        9,                  // result entries
        test1_feed,         // feed
        test1_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test2
// test absolute values stored in the middle of second boundaries

struct feed_values test2_feed[] = {
        { 500000, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

NETDATA_DOUBLE test2_results[] = {
        20, 30, 40, 50, 60, 70, 80, 90, 100
};

struct test test2 = {
        "test2",            // name
        "test absolute values stored in the middle of second boundaries",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_ABSOLUTE,    // algorithm
        10,                 // feed entries
        9,                  // result entries
        test2_feed,         // feed
        test2_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test3

struct feed_values test3_feed[] = {
        { 0, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

NETDATA_DOUBLE test3_results[] = {
        10, 10, 10, 10, 10, 10, 10, 10, 10
};

struct test test3 = {
        "test3",            // name
        "test incremental values stored at exactly second boundaries",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test3_feed,         // feed
        test3_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test4

struct feed_values test4_feed[] = {
        { 500000, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

NETDATA_DOUBLE test4_results[] = {
        10, 10, 10, 10, 10, 10, 10, 10, 10
};

struct test test4 = {
        "test4",            // name
        "test incremental values stored in the middle of second boundaries",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test4_feed,         // feed
        test4_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test5 - 32 bit overflows

struct feed_values test5_feed[] = {
        { 0,       0x00000000FFFFFFFFULL / 15 * 0 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 7 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 14 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 0 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 7 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 14 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 0 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 7 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 14 },
        { 1000000, 0x00000000FFFFFFFFULL / 15 * 0 },
};

NETDATA_DOUBLE test5_results[] = {
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15,
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15,
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15 * 7,
        0x00000000FFFFFFFFULL / 15,
};

struct test test5 = {
        "test5",            // name
        "test 32-bit incremental values overflow",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test5_feed,         // feed
        test5_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test5b - 64 bit overflows

struct feed_values test5b_feed[] = {
        { 0,       0xFFFFFFFFFFFFFFFFULL / 15 * 0 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 7 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 14 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 0 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 7 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 14 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 0 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 7 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 14 },
        { 1000000, 0xFFFFFFFFFFFFFFFFULL / 15 * 0 },
};

NETDATA_DOUBLE test5b_results[] = {
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15 * (NETDATA_DOUBLE)7,
        (NETDATA_DOUBLE)0xFFFFFFFFFFFFFFFFULL / (NETDATA_DOUBLE)15,
};

struct test test5b = {
        "test5b",            // name
        "test 64-bit incremental values overflow",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test5b_feed,        // feed
        test5b_results,     // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test6

struct feed_values test6_feed[] = {
        { 250000, 1000 },
        { 250000, 2000 },
        { 250000, 3000 },
        { 250000, 4000 },
        { 250000, 5000 },
        { 250000, 6000 },
        { 250000, 7000 },
        { 250000, 8000 },
        { 250000, 9000 },
        { 250000, 10000 },
        { 250000, 11000 },
        { 250000, 12000 },
        { 250000, 13000 },
        { 250000, 14000 },
        { 250000, 15000 },
        { 250000, 16000 },
};

NETDATA_DOUBLE test6_results[] = {
        4000, 4000, 4000, 4000
};

struct test test6 = {
        "test6",            // name
        "test incremental values updated within the same second",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        16,                 // feed entries
        4,                  // result entries
        test6_feed,         // feed
        test6_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test7

struct feed_values test7_feed[] = {
        { 500000, 1000 },
        { 2000000, 2000 },
        { 2000000, 3000 },
        { 2000000, 4000 },
        { 2000000, 5000 },
        { 2000000, 6000 },
        { 2000000, 7000 },
        { 2000000, 8000 },
        { 2000000, 9000 },
        { 2000000, 10000 },
};

NETDATA_DOUBLE test7_results[] = {
        500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500
};

struct test test7 = {
        "test7",            // name
        "test incremental values updated in long durations",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        18,                 // result entries
        test7_feed,         // feed
        test7_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test8

struct feed_values test8_feed[] = {
        { 500000, 1000 },
        { 2000000, 2000 },
        { 2000000, 3000 },
        { 2000000, 4000 },
        { 2000000, 5000 },
        { 2000000, 6000 },
};

NETDATA_DOUBLE test8_results[] = {
        1250, 2000, 2250, 3000, 3250, 4000, 4250, 5000, 5250, 6000
};

struct test test8 = {
        "test8",            // name
        "test absolute values updated in long durations",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_ABSOLUTE,    // algorithm
        6,                  // feed entries
        10,                 // result entries
        test8_feed,         // feed
        test8_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test9

struct feed_values test9_feed[] = {
        { 250000, 1000 },
        { 250000, 2000 },
        { 250000, 3000 },
        { 250000, 4000 },
        { 250000, 5000 },
        { 250000, 6000 },
        { 250000, 7000 },
        { 250000, 8000 },
        { 250000, 9000 },
        { 250000, 10000 },
        { 250000, 11000 },
        { 250000, 12000 },
        { 250000, 13000 },
        { 250000, 14000 },
        { 250000, 15000 },
        { 250000, 16000 },
};

NETDATA_DOUBLE test9_results[] = {
        4000, 8000, 12000, 16000
};

struct test test9 = {
        "test9",            // name
        "test absolute values updated within the same second",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_ABSOLUTE,    // algorithm
        16,                 // feed entries
        4,                  // result entries
        test9_feed,         // feed
        test9_results,      // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test10

struct feed_values test10_feed[] = {
        { 500000,  1000 },
        { 600000,  1000 +  600 },
        { 200000,  1600 +  200 },
        { 1000000, 1800 + 1000 },
        { 200000,  2800 +  200 },
        { 2000000, 3000 + 2000 },
        { 600000,  5000 +  600 },
        { 400000,  5600 +  400 },
        { 900000,  6000 +  900 },
        { 1000000, 6900 + 1000 },
};

NETDATA_DOUBLE test10_results[] = {
        1000, 1000, 1000, 1000, 1000, 1000, 1000
};

struct test test10 = {
        "test10",           // name
        "test incremental values updated in short and long durations",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        7,                  // result entries
        test10_feed,        // feed
        test10_results,     // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test11

struct feed_values test11_feed[] = {
        { 0, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

collected_number test11_feed2[] = {
    10, 20, 30, 40, 50, 60, 70, 80, 90, 100
};

NETDATA_DOUBLE test11_results[] = {
        50, 50, 50, 50, 50, 50, 50, 50, 50
};

NETDATA_DOUBLE test11_results2[] = {
        50, 50, 50, 50, 50, 50, 50, 50, 50
};

struct test test11 = {
        "test11",           // name
        "test percentage-of-incremental-row with equal values",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL,   // algorithm
        10,                 // feed entries
        9,                  // result entries
        test11_feed,        // feed
        test11_results,     // results
        test11_feed2,       // feed2
        test11_results2     // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test12

struct feed_values test12_feed[] = {
        { 0, 10 },
        { 1000000, 20 },
        { 1000000, 30 },
        { 1000000, 40 },
        { 1000000, 50 },
        { 1000000, 60 },
        { 1000000, 70 },
        { 1000000, 80 },
        { 1000000, 90 },
        { 1000000, 100 },
};

collected_number test12_feed2[] = {
    10*3, 20*3, 30*3, 40*3, 50*3, 60*3, 70*3, 80*3, 90*3, 100*3
};

NETDATA_DOUBLE test12_results[] = {
        25, 25, 25, 25, 25, 25, 25, 25, 25
};

NETDATA_DOUBLE test12_results2[] = {
        75, 75, 75, 75, 75, 75, 75, 75, 75
};

struct test test12 = {
        "test12",           // name
        "test percentage-of-incremental-row with equal values",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL,   // algorithm
        10,                 // feed entries
        9,                  // result entries
        test12_feed,        // feed
        test12_results,     // results
        test12_feed2,       // feed2
        test12_results2     // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test13

struct feed_values test13_feed[] = {
        { 500000,  1000 },
        { 600000,  1000 +  600 },
        { 200000,  1600 +  200 },
        { 1000000, 1800 + 1000 },
        { 200000,  2800 +  200 },
        { 2000000, 3000 + 2000 },
        { 600000,  5000 +  600 },
        { 400000,  5600 +  400 },
        { 900000,  6000 +  900 },
        { 1000000, 6900 + 1000 },
};

NETDATA_DOUBLE test13_results[] = {
        83.3333300, 100, 100, 100, 100, 100, 100
};

struct test test13 = {
        "test13",           // name
        "test incremental values updated in short and long durations",
        1,                  // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL,   // algorithm
        10,                 // feed entries
        7,                  // result entries
        test13_feed,        // feed
        test13_results,     // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test14

struct feed_values test14_feed[] = {
        {        0, 0x015397dc42151c41ULL },
        { 13573000, 0x015397e612e3ff5dULL },
        { 29969000, 0x015397f905ecdaa8ULL },
        { 29958000, 0x0153980c2a6cb5e4ULL },
        { 30054000, 0x0153981f4032fb83ULL },
        { 34952000, 0x015398355efadaccULL },
        { 25046000, 0x01539845ba4b09f8ULL },
        { 29947000, 0x0153985948bf381dULL },
        { 30054000, 0x0153986c5b9c27e2ULL },
        { 29942000, 0x0153987f888982d0ULL },
};

NETDATA_DOUBLE test14_results[] = {
        23.1383300, 21.8515600, 21.8804600, 21.7788000, 22.0112200, 22.4386100, 22.0906100, 21.9150800
};

struct test test14 = {
        "test14",            // name
        "issue #981 with real data",
        30,                 // update_every
        8,                  // multiplier
        1000000000,         // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        8,                  // result entries
        test14_feed,        // feed
        test14_results,     // results
        NULL,               // feed2
        NULL                // results2
};

struct feed_values test14b_feed[] = {
        {        0, 0 },
        { 13573000, 13573000 },
        { 29969000, 13573000 + 29969000 },
        { 29958000, 13573000 + 29969000 + 29958000 },
        { 30054000, 13573000 + 29969000 + 29958000 + 30054000 },
        { 34952000, 13573000 + 29969000 + 29958000 + 30054000 + 34952000 },
        { 25046000, 13573000 + 29969000 + 29958000 + 30054000 + 34952000 + 25046000 },
        { 29947000, 13573000 + 29969000 + 29958000 + 30054000 + 34952000 + 25046000 + 29947000 },
        { 30054000, 13573000 + 29969000 + 29958000 + 30054000 + 34952000 + 25046000 + 29947000 + 30054000 },
        { 29942000, 13573000 + 29969000 + 29958000 + 30054000 + 34952000 + 25046000 + 29947000 + 30054000 + 29942000 },
};

NETDATA_DOUBLE test14b_results[] = {
        1000000, 1000000, 1000000, 1000000, 1000000, 1000000, 1000000, 1000000
};

struct test test14b = {
        "test14b",            // name
        "issue #981 with dummy data",
        30,                 // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        8,                  // result entries
        test14b_feed,        // feed
        test14b_results,     // results
        NULL,               // feed2
        NULL                // results2
};

struct feed_values test14c_feed[] = {
        { 29000000, 29000000 },
        {  1000000, 29000000 + 1000000 },
        { 30000000, 29000000 + 1000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 },
        { 30000000, 29000000 + 1000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 + 30000000 },
};

NETDATA_DOUBLE test14c_results[] = {
        1000000, 1000000, 1000000, 1000000, 1000000, 1000000, 1000000, 1000000, 1000000
};

struct test test14c = {
        "test14c",            // name
        "issue #981 with dummy data, checking for late start",
        30,                 // update_every
        1,                  // multiplier
        1,                  // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test14c_feed,        // feed
        test14c_results,     // results
        NULL,               // feed2
        NULL                // results2
};

// --------------------------------------------------------------------------------------------------------------------
// test15

struct feed_values test15_feed[] = {
        {       0, 1068066388 },
        { 1008752, 1068822698 },
        {  993809, 1069573072 },
        {  995911, 1070324135 },
        { 1014562, 1071078166 },
        {  994684, 1071831349 },
        {  993128, 1072235739 },
        { 1010332, 1072958871 },
        { 1003394, 1073707019 },
        {  995201, 1074460255 },
};

collected_number test15_feed2[] = {
    178825286, 178825286, 178825286, 178825286, 178825498, 178825498, 179165652, 179202964, 179203282, 179204130
};

NETDATA_DOUBLE test15_results[] = {
        5857.4080000, 5898.4540000, 5891.6590000, 5806.3160000, 5914.2640000, 3202.2630000, 5589.6560000, 5822.5260000, 5911.7520000
};

NETDATA_DOUBLE test15_results2[] = {
        0.0000000, 0.0000000, 0.0024944, 1.6324779, 0.0212777, 2655.1890000, 290.5387000, 5.6733610, 6.5960220
};

struct test test15 = {
        "test15",           // name
        "test incremental with 2 dimensions",
        1,                  // update_every
        8,                  // multiplier
        1024,               // divisor
        RRD_ALGORITHM_INCREMENTAL, // algorithm
        10,                 // feed entries
        9,                  // result entries
        test15_feed,        // feed
        test15_results,     // results
        test15_feed2,       // feed2
        test15_results2     // results2
};

// --------------------------------------------------------------------------------------------------------------------

int run_test(struct test *test)
{
    fprintf(stderr, "\nRunning test '%s':\n%s\n", test->name, test->description);

    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;
    nd_profile.update_every = test->update_every;

    char name[101];
    snprintfz(name, sizeof(name) - 1, "unittest-%s", test->name);

    // create the chart
    RRDSET *st = rrdset_create_localhost("netdata", name, name, "netdata", NULL, "Unit Testing", "a value", "unittest", NULL, 1
                                         , test->update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim1", NULL, test->multiplier, test->divisor, test->algorithm);
    
    RRDDIM *rd2 = NULL;
    if(test->feed2)
        rd2 = rrddim_add(st, "dim2", NULL, test->multiplier, test->divisor, test->algorithm);

    // feed it with the test data
    time_t time_now = 0, time_start = now_realtime_sec();
    unsigned long c;
    collected_number last = 0;
    for(c = 0; c < test->feed_entries; c++) {
        if(c) {
            time_now += test->feed[c].microseconds;
            fprintf(stderr, "    > %s: feeding position %lu, after %0.3f seconds (%0.3f seconds from start), delta " NETDATA_DOUBLE_FORMAT
                ", rate " NETDATA_DOUBLE_FORMAT "\n",
                test->name, c+1,
                (float)test->feed[c].microseconds / 1000000.0,
                (float)time_now / 1000000.0,
                ((NETDATA_DOUBLE)test->feed[c].value - (NETDATA_DOUBLE)last) * (NETDATA_DOUBLE)test->multiplier / (NETDATA_DOUBLE)test->divisor,
                (((NETDATA_DOUBLE)test->feed[c].value - (NETDATA_DOUBLE)last) * (NETDATA_DOUBLE)test->multiplier / (NETDATA_DOUBLE)test->divisor) / (NETDATA_DOUBLE)test->feed[c].microseconds * (NETDATA_DOUBLE)1000000);

            // rrdset_next_usec_unfiltered(st, test->feed[c].microseconds);
            st->usec_since_last_update = test->feed[c].microseconds;
        }
        else {
            fprintf(stderr, "    > %s: feeding position %lu\n", test->name, c+1);
        }

        fprintf(stderr, "       >> %s with value " COLLECTED_NUMBER_FORMAT "\n", rrddim_name(rd), test->feed[c].value);
        rrddim_set(st, "dim1", test->feed[c].value);
        last = test->feed[c].value;

        if(rd2) {
            fprintf(stderr, "       >> %s with value " COLLECTED_NUMBER_FORMAT "\n", rrddim_name(rd2), test->feed2[c]);
            rrddim_set(st, "dim2", test->feed2[c]);
        }

        struct timeval now;
        now_realtime_timeval(&now);
        rrdset_timed_done(st, now, false);

        // align the first entry to second boundary
        if(!c) {
            fprintf(stderr, "    > %s: fixing first collection time to be %llu microseconds to second boundary\n", test->name, test->feed[c].microseconds);
            rd->collector.last_collected_time.tv_usec = st->last_collected_time.tv_usec = st->last_updated.tv_usec = test->feed[c].microseconds;
            // time_start = st->last_collected_time.tv_sec;
        }
    }

    // check the result
    int errors = 0;

    if(st->counter != test->result_entries) {
        fprintf(stderr, "    %s stored %u entries, but we were expecting %lu, ### E R R O R ###\n",
                test->name, st->counter, test->result_entries);
        errors++;
    }

    unsigned long max = (st->counter < test->result_entries)?st->counter:test->result_entries;
    for(c = 0 ; c < max ; c++) {
        NETDATA_DOUBLE v = unpack_storage_number(rd->db.data[c]);
        NETDATA_DOUBLE n = unpack_storage_number(pack_storage_number(test->results[c], SN_DEFAULT_FLAGS));
        int same = (roundndd(v * 10000000.0) == roundndd(n * 10000000.0))?1:0;
        fprintf(stderr, "    %s/%s: checking position %lu (at %"PRId64" secs), expecting value " NETDATA_DOUBLE_FORMAT
            ", found " NETDATA_DOUBLE_FORMAT ", %s\n",
            test->name, rrddim_name(rd), c+1,
            (int64_t)((rrdset_first_entry_s(st) + c * st->update_every) - time_start),
            n, v, (same)?"OK":"### E R R O R ###");

        if(!same) errors++;

        if(rd2) {
            v = unpack_storage_number(rd2->db.data[c]);
            n = test->results2[c];
            same = (roundndd(v * 10000000.0) == roundndd(n * 10000000.0))?1:0;
            fprintf(stderr, "    %s/%s: checking position %lu (at %"PRId64" secs), expecting value " NETDATA_DOUBLE_FORMAT
                ", found " NETDATA_DOUBLE_FORMAT ", %s\n",
                test->name, rrddim_name(rd2), c+1,
                (int64_t)((rrdset_first_entry_s(st) + c * st->update_every) - time_start),
                n, v, (same)?"OK":"### E R R O R ###");
            if(!same) errors++;
        }
    }

    return errors;
}

static int test_variable_renames_check_chart(RRDSET *st, const char *name, const char *previous) {
    int errors = 0;

    if(strcmp(rrdset_id(st), "chart.ID") != 0) {
        fprintf(stderr, "chart id is '%s', expected 'chart.ID'\n", rrdset_id(st));
        errors++;
    }

    if(strcmp(rrdset_name(st), name) != 0) {
        fprintf(stderr, "chart name is '%s', expected '%s'\n", rrdset_name(st), name);
        errors++;
    }

    if(rrdset_find_byname_localhost(name) != st) {
        fprintf(stderr, "chart name '%s' does not resolve to the chart\n", name);
        errors++;
    }

    if(previous && rrdset_find_byname_localhost(previous)) {
        fprintf(stderr, "old chart name '%s' still resolves\n", previous);
        errors++;
    }

    if(rrdset_find(localhost, "chart.ID", false) != st) {
        fprintf(stderr, "chart id 'chart.ID' does not resolve to the chart\n");
        errors++;
    }

    return errors;
}

static int test_variable_renames_check_dim(RRDDIM *rd, const char *id, const char *name) {
    if(strcmp(rrddim_id(rd), id) != 0 || strcmp(rrddim_name(rd), name) != 0) {
        fprintf(stderr, "dimension is id '%s' name '%s', expected id '%s' name '%s'\n",
                rrddim_id(rd), rrddim_name(rd), id, name);
        return 1;
    }
    return 0;
}

// the chart variables must carry the current dimension names, and none of the previous ones
static int test_variable_renames_check_variables(RRDSET *st, const char *dim1, const char *dim2, const char *old1, const char *old2) {
    const char *present[] = { "\"DIM1\":", "\"DIM2\":", dim1, dim2 };
    const char *absent[] = { old1, old2 };
    int errors = 0;

    BUFFER *buf = buffer_create(1, NULL);
    health_api_v1_chart_variables2json(st, buf);
    const char *json = buffer_tostring(buf);

    for(size_t i = 0; i < _countof(present); i++) {
        if(!strstr(json, present[i])) {
            fprintf(stderr, "chart variables do not contain %s\n", present[i]);
            errors++;
        }
    }

    for(size_t i = 0; i < _countof(absent); i++) {
        if(absent[i] && strstr(json, absent[i])) {
            fprintf(stderr, "chart variables still contain %s\n", absent[i]);
            errors++;
        }
    }

    if(errors)
        fprintf(stderr, "%s\n", json);

    buffer_free(buf);
    return errors;
}

static int test_variable_renames(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__ );
    int errors = 0;

    RRDSET *st = rrdset_create_localhost("chart", "ID", NULL, "family", "context", "Unit Testing", "a value", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd1 = rrddim_add(st, "DIM1", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *rd2 = rrddim_add(st, "DIM2", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    errors += test_variable_renames_check_chart(st, "chart.ID", NULL);
    errors += test_variable_renames_check_dim(rd1, "DIM1", "DIM1");
    errors += test_variable_renames_check_dim(rd2, "DIM2", "DIM2");

    rrdset_reset_name(st, "CHARTNAME1");
    errors += test_variable_renames_check_chart(st, "chart.CHARTNAME1", "chart.ID");

    rrdset_reset_name(st, "CHARTNAME2");
    errors += test_variable_renames_check_chart(st, "chart.CHARTNAME2", "chart.CHARTNAME1");

    rrddim_reset_name(st, rd1, "DIM1NAME1");
    rrddim_reset_name(st, rd2, "DIM2NAME1");
    errors += test_variable_renames_check_dim(rd1, "DIM1", "DIM1NAME1");
    errors += test_variable_renames_check_dim(rd2, "DIM2", "DIM2NAME1");
    errors += test_variable_renames_check_variables(st, "\"DIM1NAME1\":", "\"DIM2NAME1\":", NULL, NULL);

    rrddim_reset_name(st, rd1, "DIM1NAME2");
    rrddim_reset_name(st, rd2, "DIM2NAME2");
    errors += test_variable_renames_check_dim(rd1, "DIM1", "DIM1NAME2");
    errors += test_variable_renames_check_dim(rd2, "DIM2", "DIM2NAME2");
    errors += test_variable_renames_check_variables(st, "\"DIM1NAME2\":", "\"DIM2NAME2\":", "\"DIM1NAME1", "\"DIM2NAME1");

    fprintf(stderr, "%s(): %d errors\n", __FUNCTION__, errors);
    return errors ? 1 : 0;
}

int check_strdupz_path_subpath() {

    struct strdupz_path_subpath_checks {
        const char *path;
        const char *subpath;
        const char *result;
    } checks[] = {
            { "",                "",            "."                     },
            { "/",               "",            "/"                     },
            { "/etc/netdata",    "",            "/etc/netdata"          },
            { "/etc/netdata///", "",            "/etc/netdata"          },
            { "/etc/netdata///", "health.d",    "/etc/netdata/health.d" },
            { "/etc/netdata///", "///health.d", "/etc/netdata/health.d" },
            { "/etc/netdata",    "///health.d", "/etc/netdata/health.d" },
            { "",                "///health.d", "./health.d"            },
            { "/",               "///health.d", "/health.d"             },

            // terminator
            { NULL, NULL, NULL }
    };

    size_t i;
    for(i = 0; checks[i].result ; i++) {
        char *s = filename_from_path_entry_strdupz(checks[i].path, checks[i].subpath);
        fprintf(stderr, "filename_from_path_entry_strdupz(\"%s\", \"%s\") = \"%s\": ", checks[i].path, checks[i].subpath, s);
        if(!s || strcmp(s, checks[i].result) != 0) {
            freez(s);
            fprintf(stderr, "FAILED\n");
            return 1;
        }
        else {
            freez(s);
            fprintf(stderr, "OK\n");
        }
    }

    return 0;
}

static int test_incremental_sum_lookup_respects_update_every(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    const time_t update_every = 10;
    const collected_number increment = 100;
    const size_t samples = 6;
    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    time_t old_update_every = nd_profile.update_every;

    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;
    nd_profile.update_every = update_every;

    char name[101];
    snprintfz(name, sizeof(name) - 1, "unittest-incremental-sum-lookup");

    RRDSET *st = rrdset_create_localhost(
        "netdata", name, name, "netdata", NULL, "Unit Testing", "requests", "unittest", NULL, 1,
        update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "requests", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);

    time_t first_update_s = MAX(2 * API_RELATIVE_TIME_MAX, 200000000);
    st->last_collected_time.tv_sec = st->last_updated.tv_sec = first_update_s - update_every;
    st->last_collected_time.tv_usec = st->last_updated.tv_usec = 0;
    rd->collector.last_collected_time = st->last_collected_time;

    for(size_t i = 0; i <= samples; i++) {
        struct timeval now = {
            .tv_sec = first_update_s + (time_t)(i * update_every),
            .tv_usec = 0,
        };

        st->usec_since_last_update = update_every * USEC_PER_SEC;
        rrddim_timed_set_by_pointer(st, rd, now, (collected_number)(i * increment));
        rrdset_timed_done(st, now, false);
    }

    time_t before = rrdset_last_entry_s(st);
    time_t after = before - (time_t)(samples * update_every);

    ONEWAYALLOC *owa = onewayalloc_create(0);
    NETDATA_DOUBLE value = NAN;
    int value_is_null = 0;
    int ret = rrdset2value_api_v1_with_owa(
        owa, st, NULL, &value, "requests", 1, after, before, RRDR_GROUPING_SUM, NULL, 0,
        RRDR_OPTION_NOT_ALIGNED | RRDR_OPTION_SELECTED_TIER | RRDR_OPTION_MATCH_IDS, NULL, NULL, NULL, NULL,
        NULL, &value_is_null, NULL, 0, 0, QUERY_SOURCE_UNITTEST, STORAGE_PRIORITY_SYNCHRONOUS);
    onewayalloc_destroy(owa);

    NETDATA_DOUBLE expected = (NETDATA_DOUBLE)(samples * increment);
    int rc = 0;
    if(ret != HTTP_RESP_OK || value_is_null || fabsndd(value - expected) > 0.000001) {
        fprintf(
            stderr,
            "incremental sum lookup failed: ret=%d, null=%d, expected " NETDATA_DOUBLE_FORMAT
            ", got " NETDATA_DOUBLE_FORMAT "\n",
            ret, value_is_null, expected, value);
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    nd_profile.update_every = old_update_every;
    return rc;
}

static RRDSET *ram_gap_chart(const char *name, RRDDIM **rd) {
    RRDSET *st = rrdset_create_localhost(
        "netdata", name, name, "netdata", NULL, "Unit Testing", "value", "unittest", NULL, 1,
        10, RRDSET_TYPE_LINE);
    *rd = rrddim_add(st, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    return st;
}

// Stores aligned points straight into the ram engine, as streaming and replication do: one per interval from 0 to
// last (value = interval + 1), except the missed ranges. Then reads back every interval the ring still holds: each
// must have its own value, or be empty when it was missed.
static int ram_gap_check(const char *name, RRDSET *st, RRDDIM *rd, size_t last, const size_t (*missed)[2], size_t missed_count) {
    const time_t update_every = st->update_every;
    const time_t base_s = 200000000;
    const size_t entries = st->db.entries;

    for(size_t at = 0; at <= last; at++) {
        bool skip = false;
        for(size_t m = 0; m < missed_count; m++)
            if(at >= missed[m][0] && at <= missed[m][1]) skip = true;
        if(skip) continue;

        NETDATA_DOUBLE v = (NETDATA_DOUBLE)(at + 1);
        unittest_storage_engine_store_metric(
            rd->tiers[0].sch, (base_s + (time_t)at * update_every) * USEC_PER_SEC, v, v, v, 1, 0, SN_DEFAULT_FLAGS);
    }

    size_t first = (last + 1 > entries) ? last + 1 - entries : 0, errors = 0, points = 0;
    struct storage_engine_query_handle seqh;
    unittest_storage_engine_query_init(
        rd->tiers[0].seb, rd->tiers[0].smh, &seqh, base_s + (time_t)first * update_every,
        base_s + (time_t)last * update_every, STORAGE_PRIORITY_SYNCHRONOUS);

    for(size_t at = first; !unittest_storage_engine_query_is_finished(&seqh); at++) {
        STORAGE_POINT sp = unittest_storage_engine_query_next_metric(&seqh);
        points++;

        bool stored = true;
        for(size_t m = 0; m < missed_count; m++)
            if(at >= missed[m][0] && at <= missed[m][1]) stored = false;

        // compare with what the ring can hold: storage numbers round some integers
        NETDATA_DOUBLE expected = unpack_storage_number(pack_storage_number((NETDATA_DOUBLE)(at + 1), SN_DEFAULT_FLAGS));
        bool ok = sp.end_time_s == base_s + (time_t)at * update_every &&
                  (stored ? sp.sum == expected : isnan(sp.sum));
        if(!ok) {
            fprintf(stderr, "%s: interval %zu (end %" PRId64 ") holds " NETDATA_DOUBLE_FORMAT ", expected %s\n",
                    name, at, (int64_t)sp.end_time_s, sp.sum, stored ? "its own value" : "empty");
            errors++;
        }
    }
    unittest_storage_engine_query_finalize(&seqh);

    if(points != last - first + 1) {
        fprintf(stderr, "%s: read %zu points, expected %zu\n", name, points, last - first + 1);
        errors++;
    }

    rrdset_free(st);
    return errors ? 1 : 0;
}

static int test_ram_engine_gap_fills_only_missed_intervals(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDDIM *rd;
    RRDSET *st;

    // two gaps: each one must not shift the values before it
    st = ram_gap_chart("unittest-ram-gap-two-gaps", &rd);
    const size_t two_gaps[][2] = { { 4, 5 }, { 9, 9 } };
    rc += ram_gap_check("unittest-ram-gap-two-gaps", st, rd, 12, two_gaps, _countof(two_gaps));

    // the largest gap that still takes the fill path (one interval below the ring size): the first point survives
    st = ram_gap_chart("unittest-ram-gap-ring-sized", &rd);
    size_t entries = st->db.entries;
    const size_t ring_sized[][2] = { { 1, entries - 2 } };
    rc += ram_gap_check("unittest-ram-gap-ring-sized", st, rd, entries - 1, ring_sized, _countof(ring_sized));

    // gaps before and after the ring wraps around
    st = ram_gap_chart("unittest-ram-gap-wrap", &rd);
    const size_t wrap[][2] = { { entries - 3, entries - 2 }, { entries + 5, entries + 5 }, { entries + 10, entries + 12 } };
    rc += ram_gap_check("unittest-ram-gap-wrap", st, rd, entries + 20, wrap, _countof(wrap));

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc ? 1 : 0;
}

static int test_rrdmetric_algorithm_follows_rrddim(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-algo-track", "unittest-algo-track", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);

    int rc = 0;
    RRDMETRIC *rm = rrdmetric_acquired_value(rd->rrdcontexts.rrdmetric);
    if(!rm || rrdmetric_algorithm_atomic_load(rm) != RRD_ALGORITHM_INCREMENTAL) {
        fprintf(stderr, "%s: after rrddim_add INCREMENTAL, rm->algorithm = %d (want %d)\n",
                __FUNCTION__, rm ? (int)rrdmetric_algorithm_atomic_load(rm) : -1,
                (int)RRD_ALGORITHM_INCREMENTAL);
        rc = 1;
    }

    rrddim_set_algorithm(st, rd, RRD_ALGORITHM_ABSOLUTE);
    rm = rrdmetric_acquired_value(rd->rrdcontexts.rrdmetric);
    if(!rm || rrdmetric_algorithm_atomic_load(rm) != RRD_ALGORITHM_ABSOLUTE) {
        fprintf(stderr, "%s: after rrddim_set_algorithm ABSOLUTE, rm->algorithm = %d (want %d)\n",
                __FUNCTION__, rm ? (int)rrdmetric_algorithm_atomic_load(rm) : -1,
                (int)RRD_ALGORITHM_ABSOLUTE);
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrddim_add_does_not_bump_metadata_version(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-metadata-version", "unittest-metadata-version", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);

    RRDDIM *rd = rrddim_add(st, "dim1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    // An unchanged rrddim_add() must not bump the chart metadata version: the streaming sender
    // treats a bump as "re-send the whole chart definition upstream" (rrdset_check_upstream_exposed()).
    uint32_t before = rrdset_metadata_version(st);
    for(int i = 0; i < 5 ;i++)
        rrddim_add(st, "dim1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    if(rrdset_metadata_version(st) != before) {
        fprintf(stderr, "%s: repeated rrddim_add() bumped the chart metadata version (%u -> %u)\n",
                __FUNCTION__, before, rrdset_metadata_version(st));
        rc = 1;
    }

    // Marking a live dimension obsolete is a real state transition, so it MUST bump - exactly once.
    // Asserting the exact delta (not just "it changed") is what pins the contract: a path that
    // bumped twice would still re-send the chart definition twice.
    before = rrdset_metadata_version(st);
    rrddim_is_obsolete___safe_from_collector_thread(st, rd);
    if(rrdset_metadata_version(st) != before + 1) {
        fprintf(stderr, "%s: marking a dimension obsolete bumped the version by %u, expected exactly 1\n",
                __FUNCTION__, rrdset_metadata_version(st) - before);
        rc = 1;
    }

    // ...and repeating the obsolete declaration must not bump it again either.
    before = rrdset_metadata_version(st);
    for(int i = 0; i < 5 ;i++)
        rrddim_is_obsolete___safe_from_collector_thread(st, rd);
    if(rrdset_metadata_version(st) != before) {
        fprintf(stderr, "%s: repeated rrddim_is_obsolete() bumped the chart metadata version\n", __FUNCTION__);
        rc = 1;
    }

    before = rrdset_metadata_version(st);

    rrddim_add(st, "dim1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    if(rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE)) {
        fprintf(stderr, "%s: obsolete dimension was not revived by rrddim_add()\n", __FUNCTION__);
        rc = 1;
    }

    if(rrdset_metadata_version(st) != before + 1) {
        fprintf(stderr, "%s: reviving an obsolete dimension bumped the version by %u, expected exactly 1\n",
                __FUNCTION__, rrdset_metadata_version(st) - before);
        rc = 1;
    }

    // ...and once revived, further identical adds must go quiet again.
    before = rrdset_metadata_version(st);
    rrddim_add(st, "dim1", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(rrdset_metadata_version(st) != before) {
        fprintf(stderr, "%s: rrddim_add() on a revived dimension bumped the version again\n", __FUNCTION__);
        rc = 1;
    }

    rrdset_is_obsolete___safe_from_collector_thread(st);
    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrddim_scale_minimum_magnitude(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    if(rrddim_scale_magnitude(INT32_MIN) != (int64_t)INT32_MAX + 1) {
        fprintf(stderr, "%s: INT32_MIN magnitude is not representable\n", __FUNCTION__);
        rc = 1;
    }

    RRDSET *st_insert = rrdset_create_localhost(
        "netdata", "unittest-scale-min-insert", "unittest-scale-min-insert", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    RRDDIM *insert_a = rrddim_add(st_insert, "a", NULL, INT32_MIN, INT32_MIN, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *insert_b = rrddim_add(st_insert, "b", NULL, INT32_MIN, INT32_MIN, RRD_ALGORITHM_ABSOLUTE);

    if(insert_a->multiplier != INT32_MIN || insert_a->divisor != INT32_MIN ||
       insert_b->multiplier != INT32_MIN || insert_b->divisor != INT32_MIN ||
       rrdset_flag_check(st_insert, RRDSET_FLAG_HETEROGENEOUS)) {
        fprintf(stderr, "%s: identical signed-minimum dimensions were not preserved as homogeneous\n", __FUNCTION__);
        rc = 1;
    }

    RRDSET *st_multiplier = rrdset_create_localhost(
        "netdata", "unittest-scale-min-multiplier", "unittest-scale-min-multiplier", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st_multiplier, "a", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrddim_add(st_multiplier, "b", NULL, INT32_MIN, 1, RRD_ALGORITHM_ABSOLUTE);
    rrdset_flag_set(st_multiplier, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdset_update_heterogeneous_flag(st_multiplier);
    if(!rrdset_flag_check(st_multiplier, RRDSET_FLAG_HETEROGENEOUS)) {
        fprintf(stderr, "%s: differing signed-minimum multiplier was not heterogeneous\n", __FUNCTION__);
        rc = 1;
    }

    RRDSET *st_divisor = rrdset_create_localhost(
        "netdata", "unittest-scale-min-divisor", "unittest-scale-min-divisor", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st_divisor, "a", NULL, 1, INT32_MIN, RRD_ALGORITHM_ABSOLUTE);
    rrddim_add(st_divisor, "b", NULL, 1, INT32_MIN, RRD_ALGORITHM_ABSOLUTE);
    rrdset_flag_set(st_divisor, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdset_update_heterogeneous_flag(st_divisor);
    if(rrdset_flag_check(st_divisor, RRDSET_FLAG_HETEROGENEOUS)) {
        fprintf(stderr, "%s: identical signed-minimum divisors were not homogeneous\n", __FUNCTION__);
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrddim_collected_minimum_magnitude(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-collected-min-magnitude", "unittest-collected-min-magnitude", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd_int = rrddim_add(st, "int", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *rd_float = rrddim_add(st, "float", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    memset(&rd_float->collector.collected, 0, sizeof(rd_float->collector.collected));
    rrddim_option_set(rd_float, RRDDIM_OPTION_VALUE_FLOAT);

    const struct {
        collected_number value;
        uint64_t expected_max;
    } cases[] = {
        { 0, 0 },
        { 1, 1 },
        { -1, 1 },
        { LLONG_MAX, (uint64_t)LLONG_MAX },
        { -LLONG_MAX, (uint64_t)LLONG_MAX },
        { LLONG_MIN, UINT64_C(1) << 63 },
        { 7, UINT64_C(1) << 63 },
    };

    int rc = 0;
    for(size_t i = 0; i < _countof(cases); i++) {
        rrddim_set_by_pointer(st, rd_int, cases[i].value);
        uint64_t actual = rrddim_collected_max_as_uint64(rd_int);
        if(actual != cases[i].expected_max) {
            fprintf(stderr, "%s: case %zu maximum is %" PRIu64 ", expected %" PRIu64 "\n",
                    __FUNCTION__, i, actual, cases[i].expected_max);
            rc = 1;
        }
    }

    if(rd_int->collector.collected.i.collected_value_max != INT64_MIN ||
       rrddim_collected_max_as_double(rd_int) != (NETDATA_DOUBLE)(UINT64_C(1) << 63)) {
        fprintf(stderr, "%s: integer 2^63 maximum representation was not preserved\n", __FUNCTION__);
        rc = 1;
    }

    rrddim_set_by_pointer(st, rd_float, LLONG_MIN);
    rrddim_set_by_pointer(st, rd_float, 7);
    if(rd_float->collector.collected.f.collected_value_max != (NETDATA_DOUBLE)(UINT64_C(1) << 63)) {
        fprintf(stderr, "%s: float lane did not preserve the LLONG_MIN magnitude\n", __FUNCTION__);
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrdset_homogeneity_multiplier_sign(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    struct homogeneity_case {
        const char *name;
        int32_t multiplier_a;
        int32_t multiplier_b;
        int32_t divisor_a;
        int32_t divisor_b;
        RRD_ALGORITHM algorithm_a;
        RRD_ALGORITHM algorithm_b;
        bool heterogeneous;
    } cases[] = {
        { "negative-positive", -1, 1, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, false },
        { "negative-negative", -1, -1, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, false },
        { "positive-negative", 1, -1, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, false },
        { "unequal-magnitude", -1, 2, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, true },
        { "unequal-divisor", -1, 1, 1, 2, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, true },
        { "unequal-algorithm", -1, 1, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_INCREMENTAL, true },
        { "minimum-magnitude", INT32_MIN, INT32_MIN, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, false },
        { "minimum-unequal", INT32_MIN, 1, 1, 1, RRD_ALGORITHM_ABSOLUTE, RRD_ALGORITHM_ABSOLUTE, true },
    };

    int rc = 0;
    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        char id[RRD_ID_LENGTH_MAX + 1];
        snprintfz(id, RRD_ID_LENGTH_MAX, "unittest-homogeneity-%s", cases[i].name);

        RRDSET *st = rrdset_create_localhost(
            "netdata", id, id, "netdata", NULL, "Unit Testing", "x", "unittest", NULL, 1,
            nd_profile.update_every, RRDSET_TYPE_LINE);
        rrddim_add(st, "a", NULL, cases[i].multiplier_a, cases[i].divisor_a, cases[i].algorithm_a);
        rrddim_add(st, "b", NULL, cases[i].multiplier_b, cases[i].divisor_b, cases[i].algorithm_b);

        bool immediate = rrdset_flag_check(st, RRDSET_FLAG_HETEROGENEOUS);
        if(immediate != cases[i].heterogeneous) {
            fprintf(stderr, "%s: %s insertion classified heterogeneous=%d, expected %d\n",
                    __FUNCTION__, cases[i].name, immediate, cases[i].heterogeneous);
            rc = 1;
        }

        rrdset_flag_set(st, RRDSET_FLAG_HOMOGENEOUS_CHECK);
        rrdset_update_heterogeneous_flag(st);
        bool deferred = rrdset_flag_check(st, RRDSET_FLAG_HETEROGENEOUS);
        if(deferred != cases[i].heterogeneous ||
           rrdset_flag_check(st, RRDSET_FLAG_HOMOGENEOUS_CHECK)) {
            fprintf(stderr, "%s: %s deferred classified heterogeneous=%d, expected %d (check pending=%u)\n",
                    __FUNCTION__, cases[i].name, deferred, cases[i].heterogeneous,
                    rrdset_flag_check(st, RRDSET_FLAG_HOMOGENEOUS_CHECK));
            rc = 1;
        }
    }

    RRDSET *st_single = rrdset_create_localhost(
        "netdata", "unittest-homogeneity-single", "unittest-homogeneity-single", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st_single, "a", NULL, -1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrdset_flag_set(st_single, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdset_update_heterogeneous_flag(st_single);
    if(rrdset_flag_check(st_single, RRDSET_FLAG_HETEROGENEOUS) ||
       rrdset_flag_check(st_single, RRDSET_FLAG_HOMOGENEOUS_CHECK)) {
        fprintf(stderr, "%s: one negative dimension was not homogeneous after deferred recomputation\n", __FUNCTION__);
        rc = 1;
    }

    RRDSET *st_update = rrdset_create_localhost(
        "netdata", "unittest-homogeneity-update", "unittest-homogeneity-update", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st_update, "a", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrddim_add(st_update, "b", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    RRDDIM *first = NULL, *second = NULL, *rd;
    rrddim_foreach_read(rd, st_update) {
        if(!first)
            first = rd;
        else if(!second)
            second = rd;
    }
    rrddim_foreach_done(rd);

    if(!first || !second) {
        fprintf(stderr, "%s: failed to locate both metadata-update dimensions\n", __FUNCTION__);
        rc = 1;
    }
    else {
        rrddim_set_multiplier(st_update, first, -1);
        if(!rrdset_flag_check(st_update, RRDSET_FLAG_HOMOGENEOUS_CHECK)) {
            fprintf(stderr, "%s: multiplier metadata update did not request homogeneity recomputation\n", __FUNCTION__);
            rc = 1;
        }

        rrdset_update_heterogeneous_flag(st_update);
        if(rrdset_flag_check(st_update, RRDSET_FLAG_HETEROGENEOUS)) {
            fprintf(stderr, "%s: equal magnitudes became heterogeneous after first-dimension sign update\n", __FUNCTION__);
            rc = 1;
        }

        rrddim_set_multiplier(st_update, second, 2);
        rrdset_update_heterogeneous_flag(st_update);
        if(!rrdset_flag_check(st_update, RRDSET_FLAG_HETEROGENEOUS)) {
            fprintf(stderr, "%s: unequal updated magnitudes were not heterogeneous\n", __FUNCTION__);
            rc = 1;
        }

        rrddim_set_multiplier(st_update, second, -1);
        rrdset_update_heterogeneous_flag(st_update);
        if(rrdset_flag_check(st_update, RRDSET_FLAG_HETEROGENEOUS)) {
            fprintf(stderr, "%s: restoring equal negative magnitudes did not clear heterogeneity\n", __FUNCTION__);
            rc = 1;
        }
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrddim_divisor_normalization(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-divisor-normalization", "unittest-divisor-normalization", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        nd_profile.update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d", NULL, 1, 0, RRD_ALGORITHM_ABSOLUTE);

    int rc = 0;
    if(rd->divisor != 1) {
        fprintf(stderr, "%s: construction stored zero divisor as %d instead of 1\n", __FUNCTION__, rd->divisor);
        rc = 1;
    }

    if(rrddim_set_divisor(st, rd, 7) != 1 || rd->divisor != 7) {
        fprintf(stderr, "%s: valid positive divisor was not preserved\n", __FUNCTION__);
        rc = 1;
    }

    if(rrddim_set_divisor(st, rd, 0) != 1 || rd->divisor != 1) {
        fprintf(stderr, "%s: zero divisor update was not normalized to 1\n", __FUNCTION__);
        rc = 1;
    }

    if(rrddim_set_divisor(st, rd, 0) != 0 || rd->divisor != 1) {
        fprintf(stderr, "%s: repeated normalized zero update was not a no-op\n", __FUNCTION__);
        rc = 1;
    }

    if(rrddim_set_divisor(st, rd, -7) != 1 || rd->divisor != -7) {
        fprintf(stderr, "%s: valid negative divisor was not preserved\n", __FUNCTION__);
        rc = 1;
    }

    RRDDIM *same_rd = rrddim_add(st, "d", NULL, 1, 0, RRD_ALGORITHM_ABSOLUTE);
    if(same_rd != rd || rd->divisor != 1) {
        fprintf(stderr, "%s: conflict update did not preserve identity and normalize zero divisor\n", __FUNCTION__);
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// Freeing a chart must not garbage collect the chart name index. That index is a dictionary view and
// collecting a view walks all its items under the lock chart creation needs, so a cleanup sweep freeing
// N charts cost N full walks and stalled data collection on parents with churning children. The sweep
// collects it once instead.
static int test_rrdset_free_does_not_collect_name_index_per_chart(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDSET *charts[100];
    const size_t n = sizeof(charts) / sizeof(charts[0]);

    for(size_t i = 0; i < n; i++) {
        char id[64];
        snprintfz(id, sizeof(id), "unittest-name-gc-%zu", i);
        charts[i] = rrdset_create_localhost(
            "netdata", id, id, "netdata", NULL,
            "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

        if(!charts[i]) {
            fprintf(stderr, "%s: could not create chart '%s'\n", __FUNCTION__, id);
            for(size_t j = 0; j < i; j++)
                rrdset_free(charts[j]);
            default_rrd_memory_mode = old_default_rrd_memory_mode;
            return 1;
        }
    }

    DICTIONARY *names = localhost->rrdset_root_index_name;
    size_t pending_before = dictionary_pending_deletes(names);

    for(size_t i = 0; i < n; i++)
        rrdset_free(charts[i]);

    // a collection reclaims every pending item, so if freeing collected, nothing is left pending
    size_t pending_after_free = dictionary_pending_deletes(names);
    if(pending_after_free != pending_before + n) {
        fprintf(stderr, "%s: freeing %zu charts left %zu deleted names pending (%zu before), expected %zu more - "
                        "freeing collected the name index\n",
                __FUNCTION__, n, pending_after_free, pending_before, n);
        rc = 1;
    }

    // what the cleanup sweep does after freeing charts
    dictionary_garbage_collect(names);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    if(dictionary_pending_deletes(names)) {
        fprintf(stderr, "%s: collecting the name index left %zu deleted names pending\n",
                __FUNCTION__, dictionary_pending_deletes(names));
        rc = 1;
    }

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// The new chart must still own its instance and its metric after the old chart is destroyed.
static int relinked_chart_check(const char *function, RRDSET *st, RRDDIM *rd) {
    int rc = 0;

    RRDINSTANCE *ri = st->rrdcontexts.rrdinstance ? rrdinstance_acquired_value(st->rrdcontexts.rrdinstance) : NULL;
    if(!ri || rrdinstance_rrdset_atomic_load(ri) != st) {
        fprintf(stderr, "%s: the re-created chart lost its instance\n", function);
        rc = 1;
    }
    else if(rrd_flag_check(ri, RRD_FLAG_OWN_LABELS)) {
        fprintf(stderr, "%s: the instance of the re-created chart no longer uses its labels\n", function);
        rc = 1;
    }
    else if(dictionary_acquired_item_references((DICTIONARY_ITEM *)st->rrdcontexts.rrdinstance) != 1) {
        // the old chart must have released its reference, once
        fprintf(stderr, "%s: the instance has %zu references, expected only the re-created chart's\n", function,
                dictionary_acquired_item_references((DICTIONARY_ITEM *)st->rrdcontexts.rrdinstance));
        rc = 1;
    }

    if(rd) {
        RRDMETRIC *rm = rd->rrdcontexts.rrdmetric ? rrdmetric_acquired_value(rd->rrdcontexts.rrdmetric) : NULL;
        if(!rm || rrdmetric_rrddim_atomic_load(rm) != rd) {
            fprintf(stderr, "%s: the re-created dimension lost its metric\n", function);
            rc = 1;
        }
        else if(dictionary_acquired_item_references((DICTIONARY_ITEM *)rd->rrdcontexts.rrdmetric) != 1) {
            fprintf(stderr, "%s: the metric has %zu references, expected only the re-created dimension's\n", function,
                    dictionary_acquired_item_references((DICTIONARY_ITEM *)rd->rrdcontexts.rrdmetric));
            rc = 1;
        }
    }

    return rc;
}

static RRDSET *relinked_chart_create(const char *id) {
    RRDSET *st = rrdset_create_localhost(
        "netdata", id, id, "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    return st;
}

// A freed chart is destroyed when its last index entry goes, and the name index keeps its deleted entries
// until the next collection, so a chart re-created with the same id (a systemd unit that comes back)
// takes over the instance while the old chart still exists. Here the name insert of the new chart
// destroys the old one, which must leave the instance to the new chart.
static int test_rrdset_recreated_chart_keeps_its_instance(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    rrdset_free(relinked_chart_create("unittest-relink-name"));
    RRDSET *st = relinked_chart_create("unittest-relink-name");
    int rc = relinked_chart_check(__FUNCTION__, st, rrddim_find(st, "d", false));
    rrdset_free(st);

    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// A reference held across the re-creation destroys the old chart after the new one has its dimensions,
// so the metrics have moved to the new dimensions too and must stay with them.
static int test_rrdset_recreated_dimension_keeps_its_metric(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDSET *old = relinked_chart_create("unittest-relink-ref");
    RRDSET_ACQUIRED *rsa = rrdset_find_and_acquire(localhost, rrdset_id(old), true);
    rrdset_free(old);
    RRDSET *st = relinked_chart_create("unittest-relink-ref");
    if(rsa)
        rrdset_acquired_release(rsa);
    else {
        fprintf(stderr, "%s: could not acquire the old chart\n", __FUNCTION__);
        rc = 1;
    }

    // what the obsolete charts cleanup does: this destroys the old chart
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);
    rc += relinked_chart_check(__FUNCTION__, st, rrddim_find(st, "d", false));
    rrdset_free(st);

    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc ? 1 : 0;
}

// A chart that changes context moves to a new instance; the old instance it still owns is marked deleted
// and its metrics are released by the dimensions that still own them.
static int test_rrdset_context_switch_releases_old_instance(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-relink-ctx", NULL, "netdata", "unittest.relink_a",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    RRDINSTANCE_ACQUIRED *ria_old = rrdinstance_acquired_dup(st->rrdcontexts.rrdinstance);

    RRDSET *st2 = rrdset_create_localhost(
        "netdata", "unittest-relink-ctx", NULL, "netdata", "unittest.relink_b",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    RRDINSTANCE *ri_old = rrdinstance_acquired_value(ria_old);
    if(st2 != st) {
        fprintf(stderr, "%s: changing the context created a new chart\n", __FUNCTION__);
        rc = 1;
    }
    else if(rrdinstance_acquired_value(st->rrdcontexts.rrdinstance) == ri_old) {
        fprintf(stderr, "%s: the chart did not move to a new instance\n", __FUNCTION__);
        rc = 1;
    }
    else if(rrdinstance_rrdset_atomic_load(ri_old) != NULL || !rrd_flag_check(ri_old, RRD_FLAG_DELETED)) {
        fprintf(stderr, "%s: the old instance is still linked or not deleted\n", __FUNCTION__);
        rc = 1;
    }
    else
        rc = relinked_chart_check(__FUNCTION__, st, rrddim_find(st, "d", false));

    rrdinstance_release(ria_old);
    rrdset_free(st);

    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// A context with nothing left after sanitizing is treated as not given: a new chart gets its id as context and
// an existing chart keeps the context it has. Either way the chart is linked to an instance and takes dimensions.
static int test_rrdset_blank_context_is_not_used(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;

    // long enough to push everything else out of the truncated chart id
    char blank_type[RRD_ID_LENGTH_MAX + 10];
    memset(blank_type, '_', sizeof(blank_type) - 1);
    blank_type[sizeof(blank_type) - 1] = '\0';

    static const char *blanks[] = { NULL, "", " ", " \t ", "\x01", "_", "___", " _ " };

    for(size_t i = 0; i < _countof(blanks) * 2; i++) {
        const char *blank = blanks[i / 2];
        bool blank_id = i % 2;

        RRDSET *st = rrdset_create_localhost(
            blank_id ? blank_type : "netdata", "unittest-blank-context", NULL, "netdata", blank,
            "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

        const char *expected = blank_id ? "unknown" : "netdata.unittest-blank-context";
        if(strcmp(rrdset_context(st), expected) != 0 || !st->rrdcontexts.rrdinstance) {
            fprintf(stderr, "%s: new chart, blank context %zu, blank id %d: context is '%s' instead of '%s'%s\n",
                    __FUNCTION__, i / 2, blank_id, rrdset_context(st), expected,
                    st->rrdcontexts.rrdinstance ? "" : ", without an instance");
            rc = 1;
        }
        else {
            RRDDIM *rd = rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            if(!rd->rrdcontexts.rrdmetric) {
                fprintf(stderr, "%s: new chart, blank context %zu: the dimension has no metric\n", __FUNCTION__, i / 2);
                rc = 1;
            }
        }

        rrdset_free(st);
        dictionary_garbage_collect(localhost->rrdset_root_index_name);
        dictionary_garbage_collect(localhost->rrdset_root_index);
    }

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-blank-context", NULL, "netdata", "unittest.blank_context",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDINSTANCE *ri = rrdinstance_acquired_value(st->rrdcontexts.rrdinstance);
    uint32_t version = rrdset_metadata_version(st);

    for(size_t i = 0; i < _countof(blanks); i++) {
        rrdset_create_localhost(
            "netdata", "unittest-blank-context", NULL, "netdata", blanks[i],
            "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

        if(strcmp(rrdset_context(st), "unittest.blank_context") != 0 ||
           rrdinstance_acquired_value(st->rrdcontexts.rrdinstance) != ri) {
            fprintf(stderr, "%s: existing chart, blank context %zu: the context changed to '%s'\n",
                    __FUNCTION__, i, rrdset_context(st));
            rc = 1;
        }

        if(rrdset_metadata_version(st) != version) {
            fprintf(stderr, "%s: existing chart, blank context %zu: reported as a metadata change\n", __FUNCTION__, i);
            rc = 1;
            version = rrdset_metadata_version(st);
        }
    }

    rrdset_free(st);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// Health acquires the chart of every alert on every pass. That acquire must not touch last_accessed,
// or an obsolete chart with an alert never ages past "cleanup obsolete charts after" and is never freed
// (regressed by #23081). Real readers (rrdset_find_and_acquire()) must still touch it.
static int test_health_acquire_keeps_obsolete_chart_unaccessed(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-health-acquire", "unittest-health-acquire", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    rrdset_is_obsolete___safe_from_collector_thread(st);

    const time_t long_ago = 1;
    rrdset_set_last_accessed_time_s(st, long_ago);

    RRDCALC alert = { 0 };
    alert.chart = string_strdupz(rrdset_id(st));
    alert.rrdset = st;

    RRDSET *linked = NULL;
    RRDSET_ACQUIRED *rsa = rrdcalc_rrdset_acquire_linked(localhost, &alert, &linked);
    if(!rsa || linked != st) {
        fprintf(stderr, "%s: health could not acquire the obsolete chart of its alert\n", __FUNCTION__);
        rc = 1;
    }
    if(rsa)
        rrdset_acquired_release(rsa);

    if(rrdset_last_accessed_time_s(st) != long_ago) {
        fprintf(stderr, "%s: health acquiring the chart touched last_accessed, the chart can never be freed\n",
                __FUNCTION__);
        rc = 1;
    }

    rsa = rrdset_find_and_acquire(localhost, rrdset_id(st), true);
    if(!rsa || rrdset_last_accessed_time_s(st) == long_ago) {
        fprintf(stderr, "%s: a reader acquiring the chart did not touch last_accessed\n", __FUNCTION__);
        rc = 1;
    }
    if(rsa)
        rrdset_acquired_release(rsa);

    string_freez(alert.chart);
    rrdset_free(st);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// A query keeps the chart of every instance it looks up (rrdinstance_rrdset_cached()) and reuses it, without a
// lookup, only while the chart is still indexed and still linked to that instance: the answer a fresh
// rrdinstance_rrdset_acquire() would give. Neither the reuse nor the labels touch last_accessed.
// lookups are counted only in builds with dictionary statistics (NETDATA_INTERNAL_CHECKS)
#ifdef DICT_WITH_STATS
#define CHART_LOOKUPS_COUNTED 1
static size_t chart_lookups(void) {
    return __atomic_load_n(&dictionary_stats_category_rrdset.ops.searches, __ATOMIC_RELAXED);
}
#else
#define CHART_LOOKUPS_COUNTED 0
static size_t chart_lookups(void) {
    return 0;
}
#endif

static int test_rrdinstance_rrdset_cached_follows_the_instance(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
#define CHART_CACHE_CHECK(cond, msg) do { if(!(cond)) { fprintf(stderr, "%s: %s\n", __FUNCTION__, msg); rc = 1; } } while(0)

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-chart-cache", NULL, "netdata", "unittest.chart_cache_a",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrdset_set_last_accessed_time_s(st, 1);

    RRDINSTANCE_ACQUIRED *ria = rrdinstance_acquired_dup(st->rrdcontexts.rrdinstance);
    RRDSET_ACQUIRED *cache = NULL;

    size_t lookups = chart_lookups();
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == st && cache, "the linked chart was not found");
    CHART_CACHE_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() - lookups == 1, "the first use did not look the chart up once");
    size_t refs = cache ? dictionary_acquired_item_references((DICTIONARY_ITEM *)cache) : 0;

    RRDSET_ACQUIRED *held = cache;
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == st && cache == held, "the held chart was not reused");
    CHART_CACHE_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() - lookups == 1, "reusing the held chart looked it up again");

    RRDINSTANCE_LABELS_REF lref = rrdinstance_labels_acquire_held(ria, cache, NULL);
    CHART_CACHE_CHECK(lref.labels == st->rrdlabels && lref.rsa == held, "the labels are not the held chart's");
    CHART_CACHE_CHECK(dictionary_acquired_item_references((DICTIONARY_ITEM *)held) == refs + 1,
                      "the labels do not hold a reference of their own");
    rrdinstance_labels_release(&lref);
    CHART_CACHE_CHECK(dictionary_acquired_item_references((DICTIONARY_ITEM *)held) == refs,
                      "releasing the labels did not release their reference");
    CHART_CACHE_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() - lookups == 1, "the labels looked the chart up again");
    CHART_CACHE_CHECK(rrdset_last_accessed_time_s(st) == 1, "the cache touched last_accessed");

    // the chart side of the link: while a chart changes context it points to its new instance before the old
    // instance lets go of it (rrdinstance_from_rrdset()), and must not be reused for the old one then
    RRDINSTANCE_ACQUIRED *linked = st->rrdcontexts.rrdinstance;
    st->rrdcontexts.rrdinstance = NULL;
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == NULL && cache == NULL,
                      "the chart was reused while it points to another instance");
    st->rrdcontexts.rrdinstance = linked;
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == st && cache == held, "the chart was not found again");

    // the chart moves to another context: it is no longer this instance's chart
    RRDSET *st2 = rrdset_create_localhost(
        "netdata", "unittest-chart-cache", NULL, "netdata", "unittest.chart_cache_b",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    CHART_CACHE_CHECK(st2 == st, "changing the context created a new chart");
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == NULL && cache == NULL,
                      "the chart was reused after it moved to another instance");
    CHART_CACHE_CHECK(dictionary_acquired_item_references((DICTIONARY_ITEM *)held) == refs - 1,
                      "the chart of the old instance was not released");

    lref = rrdinstance_labels_acquire_held(ria, cache, NULL);
    CHART_CACHE_CHECK(lref.rsa == NULL && cache == NULL, "the labels of the old instance hold the moved chart");
    rrdinstance_labels_release(&lref);
    rrdinstance_release(ria);

    // the chart is freed while held: once it is deleted it is not reused, even though its instance (whose unlink
    // waits for the last reference) still points to it
    ria = rrdinstance_acquired_dup(st->rrdcontexts.rrdinstance);
    if(rrdinstance_rrdset_cached(ria, &cache) != st || !cache) {
        // without that reference rrdset_free() would free the chart, and the checks below would read freed memory
        fprintf(stderr, "%s: the moved chart was not found\n", __FUNCTION__);
        rrdset_acquired_release(cache);
        rrdinstance_release(ria);
        rrdset_free(st);
        default_rrd_memory_mode = old_default_rrd_memory_mode;
        return 1;
    }
    rrdset_free(st);
    lref = rrdinstance_labels_acquire_held(ria, cache, NULL);
    CHART_CACHE_CHECK(lref.labels == st->rrdlabels && lref.rsa == cache,
                      "the labels of a deleted chart we hold, still linked to the instance, were not given");
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == NULL && cache == NULL,
                      "a deleted chart was reused");

    // the cache let it go, but the labels still hold the chart: its labels can be given again from that reference
    RRDINSTANCE_LABELS_REF lref2 = rrdinstance_labels_acquire_held(ria, cache, lref.rsa);
    CHART_CACHE_CHECK(lref2.labels == st->rrdlabels, "the labels of a deleted chart held by labels were not given");
    rrdinstance_labels_release(&lref2);

    // re-created with the same id (the deleted one still held by the labels): the new chart takes the instance
    // over and is found for it
    RRDSET *st3 = rrdset_create_localhost(
        "netdata", "unittest-chart-cache", NULL, "netdata", "unittest.chart_cache_b",
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);
    CHART_CACHE_CHECK(rrdinstance_rrdset_cached(ria, &cache) == st3 && cache, "the re-created chart was not found");

    // the old chart, no longer the instance's, does not hide the one that is
    lookups = chart_lookups();
    lref2 = rrdinstance_labels_acquire_held(ria, lref.rsa, cache);
    CHART_CACHE_CHECK(lref2.labels == st3->rrdlabels && lref2.rsa == cache,
                      "a held chart that is no longer the instance's hid the one that is");
    CHART_CACHE_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() == lookups, "the labels of a held chart were looked up");
    rrdinstance_labels_release(&lref2);
    rrdinstance_labels_release(&lref);
    rrdset_acquired_release(cache);
    cache = NULL;
    rrdinstance_release(ria);
    rrdset_free(st3);

    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

#undef CHART_CACHE_CHECK
    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// A v2+ query looks the chart of each instance up once and keeps it until the query is released; v1 queries keep
// no chart. The metrics of a queried chart set its last_accessed in both.
static int test_query_target_looks_each_chart_up_once(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
#define QT_CHART_CHECK(cond, msg) do { if(!(cond)) { fprintf(stderr, "%s: v%u: %s\n", __FUNCTION__, version, msg); rc = 1; } } while(0)

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-qt-chart-cache", "unittest-qt-chart-cache", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    const time_t base_s = 200000000;
    for(size_t at = 0; at < 10; at++)
        unittest_storage_engine_store_metric(
            rd->tiers[0].sch, (base_s + (time_t)at) * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);

    RRDSET_ACQUIRED *probe = rrdset_acquire(localhost, rrdset_id(st));
    const size_t refs = dictionary_acquired_item_references((DICTIONARY_ITEM *)probe) - 1;
    rrdset_acquired_release(probe);

    for(uint32_t version = 2; version >= 1; version--) {
        rrdset_set_last_accessed_time_s(st, 1);

        QUERY_TARGET_REQUEST request = {
            .version = version,
            .st = st,
            .after = base_s,
            .before = base_s + 9,
            .points = 2,
            .time_group_method = RRDR_GROUPING_AVERAGE,
            .query_source = QUERY_SOURCE_UNITTEST,
            .priority = STORAGE_PRIORITY_SYNCHRONOUS,
        };

        size_t lookups = chart_lookups();
        QUERY_TARGET *qt = query_target_create(&request);
        QT_CHART_CHECK(qt && qt->instances.used == 1 && qt->query.used == 1, "the chart was not queried");
        if(!qt || qt->instances.used != 1) {
            query_target_release(qt);
            continue;
        }

        QUERY_INSTANCE *qi = query_instance(qt, 0);
        QT_CHART_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() - lookups == 1, "building the query did not look the chart up once");
        QT_CHART_CHECK(rrdset_last_accessed_time_s(st) != 1, "the queried chart was not marked accessed");

        QT_CHART_CHECK(version >= 2 ? qi->rsa != NULL : qi->rsa == NULL,
                       version >= 2 ? "the query did not keep the chart" : "a v1 query kept the chart");

        lookups = chart_lookups();
        QT_CHART_CHECK(query_instance_labels(qi) == st->rrdlabels, "the labels are not the chart's");
        QT_CHART_CHECK(version >= 2 || qi->rsa == NULL, "reading the labels made a v1 query keep the chart");
        QT_CHART_CHECK(query_instance_rrdset(qi) == st, "the instance chart is not the chart");
        // v1 holds no chart, so the labels and the chart are looked up once each
        QT_CHART_CHECK(!CHART_LOOKUPS_COUNTED || chart_lookups() - lookups == (version >= 2 ? 0 : 2),
                       "the labels and the chart were not served from the query's reference");

        // the instance keeps the chart now in every version (the test asked for it), its labels hold one more
        probe = rrdset_acquire(localhost, rrdset_id(st));
        size_t now_refs = dictionary_acquired_item_references((DICTIONARY_ITEM *)probe) - 1;
        rrdset_acquired_release(probe);
        QT_CHART_CHECK(now_refs == refs + 2, "the query does not hold exactly two references on the chart");

        query_target_release(qt);

        probe = rrdset_acquire(localhost, rrdset_id(st));
        now_refs = dictionary_acquired_item_references((DICTIONARY_ITEM *)probe) - 1;
        rrdset_acquired_release(probe);
        QT_CHART_CHECK(now_refs == refs, "releasing the query did not release its chart references");
    }

#undef QT_CHART_CHECK
    rrdset_free(st);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// true when a host remover could take the host now (see metadata_lifetime_lock); leaves it as it was
static bool host_removable(RRDHOST *host) {
    if(!rw_spinlock_trywrite_lock(&host->metadata_lifetime_lock))
        return false;

    rw_spinlock_write_unlock(&host->metadata_lifetime_lock);
    return true;
}

static bool query_target_unittest_interrupt(void *data __maybe_unused) {
    return true;
}

// A query over all hosts pins the hosts it keeps until it is released, so they cannot be removed under it (its
// chart references read the host when released); hosts it does not keep are not left pinned.
static int test_query_target_pins_its_hosts(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
#define QT_PIN_CHECK(cond, msg) do { if(!(cond)) { fprintf(stderr, "%s: %s\n", __FUNCTION__, msg); rc = 1; } } while(0)

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-qt-host-pin", "unittest-qt-host-pin", "netdata", "unittest.qt_host_pin",
        "Unit Testing", "x", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!st->rrdcontexts.rrdinstance)
        rrdinstance_from_rrdset(st);

    const time_t base_s = 200000000;
    for(size_t at = 0; at < 10; at++)
        unittest_storage_engine_store_metric(
            rd->tiers[0].sch, (base_s + (time_t)at) * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);

    QT_PIN_CHECK(host_removable(localhost), "the host is pinned before any query");

    QUERY_TARGET_REQUEST request = {
        .version = 2,
        .scope_contexts = NULL,
        .contexts = "unittest.qt_host_pin",
        .after = base_s,
        .before = base_s + 9,
        .points = 2,
        .time_group_method = RRDR_GROUPING_AVERAGE,
        .query_source = QUERY_SOURCE_UNITTEST,
        .priority = STORAGE_PRIORITY_SYNCHRONOUS,
    };

    // the query keeps the host: it cannot be removed until the query is released
    QUERY_TARGET *qt = query_target_create(&request);
    QT_PIN_CHECK(qt && qt->nodes.used == 1 && qt->instances.used == 1 && qt->query.used == 1 &&
                 query_instance(qt, 0)->rsa, "the chart was not queried");
    QT_PIN_CHECK(qt && qt->nodes.used == 1 && query_node(qt, 0)->rrdhost == localhost && query_node(qt, 0)->pinned,
                 "the node of the host does not pin it");
    QT_PIN_CHECK(!host_removable(localhost), "the host can be removed while a query keeps it");
    query_target_release(qt);
    QT_PIN_CHECK(host_removable(localhost), "releasing the query did not unpin the host");

    // nothing matches on the host: its node is dropped, and with it the pin
    QUERY_TARGET_REQUEST request_nothing = request;
    request_nothing.received_ut = 0;
    request_nothing.scope_contexts = NULL;  // query_target_create() filled it in from contexts
    request_nothing.contexts = "unittest.qt_host_pin_nothing_matches_this";
    qt = query_target_create(&request_nothing);
    QT_PIN_CHECK(qt && qt->nodes.used == 0, "a host with nothing to query was kept");
    QT_PIN_CHECK(host_removable(localhost), "a host the query did not keep is pinned");
    query_target_release(qt);

    // out of the scope of the query: not pinned
    QUERY_TARGET_REQUEST request_other_nodes = request;
    request_other_nodes.received_ut = 0;
    request_other_nodes.scope_contexts = NULL;
    request_other_nodes.scope_nodes = "unittest-no-such-node";
    qt = query_target_create(&request_other_nodes);
    QT_PIN_CHECK(qt && qt->nodes.used == 0, "a host out of scope was queried");
    QT_PIN_CHECK(host_removable(localhost), "a host out of scope is pinned");
    query_target_release(qt);

    // cancelled while visiting the host, before it made a node: the host is released
    QUERY_TARGET_REQUEST request_cancelled = request;
    request_cancelled.received_ut = 0;
    request_cancelled.scope_contexts = NULL;
    request_cancelled.interrupt_callback = query_target_unittest_interrupt;
    qt = query_target_create(&request_cancelled);
    QT_PIN_CHECK(qt && qt->internal.cancelled && qt->nodes.used == 0, "the query was not cancelled before the host");
    QT_PIN_CHECK(host_removable(localhost), "a cancelled query left the host pinned");
    query_target_release(qt);

    // a host being removed (its remover holds the lifetime lock) is left out of the query
    if(rw_spinlock_trywrite_lock(&localhost->metadata_lifetime_lock)) {
        QUERY_TARGET_REQUEST request_removing = request;
        request_removing.received_ut = 0;
        request_removing.scope_contexts = NULL;
        qt = query_target_create(&request_removing);
        QT_PIN_CHECK(qt && qt->nodes.used == 0, "a host being removed was queried");
        query_target_release(qt);

        // with no host to visit, a cancelled query is still reported as cancelled
        request_removing = request_cancelled;
        request_removing.received_ut = 0;
        request_removing.scope_contexts = NULL;
        qt = query_target_create(&request_removing);
        QT_PIN_CHECK(qt && qt->internal.cancelled, "a cancelled query with no host to visit was not reported cancelled");
        query_target_release(qt);

        rw_spinlock_write_unlock(&localhost->metadata_lifetime_lock);
    }
    else
        QT_PIN_CHECK(false, "the host could not be locked as a remover");

#undef QT_PIN_CHECK
    rrdset_free(st);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_rrdset_rejects_invalid_update_every(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    time_t old_update_every = nd_profile.update_every;
    const time_t original_update_every = 5;

    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;
    nd_profile.update_every = original_update_every;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-update-every-guard", "unittest-update-every-guard", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1,
        original_update_every, RRDSET_TYPE_LINE);

    uint32_t old_min_update_every =
        __atomic_load_n(&st->rrdhost->stream.rcv.min_update_every, __ATOMIC_RELAXED);
    uint32_t old_min_update_every_applied =
        __atomic_load_n(&st->rrdhost->stream.rcv.min_update_every_applied, __ATOMIC_RELAXED);

    int rc = 0;
    time_t previous = rrdset_set_update_every_s(st, 0);
    if(previous != original_update_every || st->update_every != original_update_every) {
        fprintf(stderr, "%s: zero update every changed chart from %ld to %d\n",
                __FUNCTION__, (long)previous, st->update_every);
        rc = 1;
    }

    previous = rrdset_set_update_every_s(st, -1);
    if(previous != original_update_every || st->update_every != original_update_every) {
        fprintf(stderr, "%s: negative update every changed chart from %ld to %d\n",
                __FUNCTION__, (long)previous, st->update_every);
        rc = 1;
    }

    if(sizeof(time_t) > sizeof(int32_t)) {
        time_t too_large_update_every = (time_t)INT32_MAX;
        too_large_update_every++;
        previous = rrdset_set_update_every_s(st, too_large_update_every);
        if(previous != original_update_every || st->update_every != original_update_every) {
            fprintf(stderr, "%s: out-of-range update every changed chart from %ld to %d\n",
                    __FUNCTION__, (long)previous, st->update_every);
            rc = 1;
        }
    }

    const time_t maximum_update_every = INT32_MAX;
    previous = rrdset_set_update_every_s(st, maximum_update_every);
    if(previous != original_update_every || st->update_every != maximum_update_every) {
        fprintf(stderr, "%s: valid update every did not change chart from %ld to %ld; current %d\n",
                __FUNCTION__, (long)previous, (long)maximum_update_every, st->update_every);
        rc = 1;
    }

    if(st->update_every != original_update_every)
        rrdset_set_update_every_s(st, original_update_every);

    // a new chart with an invalid update every gets the default one
    const int invalid_update_every[] = { 0, -1, -1073741824 };
    for(size_t i = 0; i < sizeof(invalid_update_every) / sizeof(invalid_update_every[0]); i++) {
        char id[64];
        snprintfz(id, sizeof(id), "unittest-update-every-new-%zu", i);
        RRDSET *st2 = rrdset_create_localhost(
            "netdata", id, id, "netdata", NULL, "Unit Testing", "x", "unittest", NULL, 1,
            invalid_update_every[i], RRDSET_TYPE_LINE);
        if(st2->update_every != original_update_every) {
            fprintf(stderr, "%s: new chart with update every %d got %d instead of %ld\n",
                    __FUNCTION__, invalid_update_every[i], st2->update_every, (long)original_update_every);
            rc = 1;
        }
        rrdset_free(st2);
    }

    // a tier update every that does not fit in INT32_MAX is 0 (the tier stores nothing), never a wrapped value
    {
        RRDHOST *h = callocz(1, sizeof(*h));
        RRDSET *s = callocz(1, sizeof(*s));
        s->rrdhost = h;
        h->db[0].tier_grouping = 1;
        h->db[1].tier_grouping = 60;

        const struct { int update_every; size_t tier; uint32_t expected; } cases[] = {
            { 1, 0, 1 },
            { 1, 1, 60 },
            { INT32_MAX, 0, INT32_MAX },
            { INT32_MAX / 60, 1, (INT32_MAX / 60) * 60 },
            { INT32_MAX / 60 + 1, 1, 0 },
            { 1073741824, 1, 0 },       // 2^30 x 60 wraps to 0 in 32 bits
            { -1073741824, 1, 0 },
        };
        for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
            s->update_every = cases[i].update_every;
            uint32_t got = rrdset_tier_update_every_s(s, cases[i].tier);
            if(got != cases[i].expected) {
                fprintf(stderr, "%s: tier %zu update every of chart update every %d is %u, expected %u\n",
                        __FUNCTION__, cases[i].tier, cases[i].update_every, got, cases[i].expected);
                rc = 1;
            }
        }

        freez(s);
        freez(h);
    }

    __atomic_store_n(&st->rrdhost->stream.rcv.min_update_every, UINT32_MAX, __ATOMIC_RELAXED);
    __atomic_store_n(&st->rrdhost->stream.rcv.min_update_every_applied, UINT32_MAX, __ATOMIC_RELAXED);

    const time_t valid_update_every = 300;
    previous = rrdset_set_update_every_s(st, valid_update_every);
    if(previous != original_update_every || st->update_every != valid_update_every) {
        fprintf(stderr, "%s: cadence update every did not change chart from %ld to %ld; current %d\n",
                __FUNCTION__, (long)previous, (long)valid_update_every, st->update_every);
        rc = 1;
    }

    uint32_t min_update_every =
        __atomic_load_n(&st->rrdhost->stream.rcv.min_update_every, __ATOMIC_RELAXED);
    if(min_update_every != valid_update_every) {
        fprintf(stderr, "%s: valid update every selected minimum %u instead of %" PRId64 " seconds\n",
                __FUNCTION__, min_update_every, (int64_t)valid_update_every);
        rc = 1;
    }

    rrdset_set_update_every_s(st, 600);
    min_update_every = __atomic_load_n(&st->rrdhost->stream.rcv.min_update_every, __ATOMIC_RELAXED);
    if(min_update_every != valid_update_every) {
        fprintf(stderr, "%s: receiver minimum increased from %" PRId64 " to %u seconds\n",
                __FUNCTION__, (int64_t)valid_update_every, min_update_every);
        rc = 1;
    }

    if(st->update_every != original_update_every)
        rrdset_set_update_every_s(st, original_update_every);

    __atomic_store_n(&st->rrdhost->stream.rcv.min_update_every, old_min_update_every, __ATOMIC_RELAXED);
    __atomic_store_n(
        &st->rrdhost->stream.rcv.min_update_every_applied, old_min_update_every_applied, __ATOMIC_RELAXED);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    nd_profile.update_every = old_update_every;
    return rc;
}

// --------------------------------------------------------------------------------------------------------------------
// Receiver replication counter ownership.
//
// The low half of host->stream.rcv.status.replication.charts_started_and_remaining counts charts whose
// receiver replication is outstanding; the high half counts claims that won the transition in this
// connection generation. The invariant these tests guard: a chart holds at most one contribution, it
// holds one exactly while RRDSET_FLAG_RECEIVER_REPLICATION_IN_PROGRESS is set, and it is released
// exactly once - by whichever of replay completion, the connect/disconnect reset, or chart teardown
// wins the transition. The outstanding half must never wrap below zero.

// These tests drive the PRODUCTION claim and release (rrdhost_receiver_replication_claim /
// _release, declared in rrdset.h) rather than a parallel copy, so a change to the ownership sequence
// cannot silently stop being tested.

// A chart destroyed while its receiver replication is outstanding must release its contribution.
// Reachable in production: rrdset_is_replicating() (rrdset.h) tests the two directions as one OR-pair,
// and a chart is created with BOTH *_REPLICATION_FINISHED flags set (rrdset_insert_callback), so a
// sender-FINISHED bit makes the macro false while receiver replication is still in progress -- and
// svc_rrdhost_cleanup_charts_marked_obsolete() (daemon/service.c) gates deletion on that macro.
static int test_receiver_replication_released_on_chart_teardown(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-rcv-repl-teardown", "unittest-rcv-repl-teardown", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    RRDHOST *host = st->rrdhost;
    uint32_t before = rrdhost_receiver_replicating_charts(host);
    uint64_t saved_accounting = rrdhost_receiver_replication_accounting(host);

    rrdhost_receiver_replication_claim(st);

    uint32_t claimed = rrdhost_receiver_replicating_charts(host);
    if(claimed != before + 1) {
        fprintf(stderr, "%s: claiming receiver replication moved the counter from %u to %u, expected %u\n",
                __FUNCTION__, before, claimed, before + 1);
        rc = 1;
    }

    rrdset_free(st);

    uint32_t after = rrdhost_receiver_replicating_charts(host);
    if(after != before) {
        fprintf(stderr,
                "%s: destroying a chart with receiver replication outstanding left the counter at %u, expected %u\n",
                __FUNCTION__, after, before);
        rc = 1;
    }

    rrdhost_receiver_replication_accounting_restore(host, saved_accounting);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// A release that would take the counter below zero must not wrap it to UINT32_MAX and pin the host in
// `replicating` forever. There are four release sites and the counter is a uint32_t, so a single
// unowned release is a permanent, host-wide observability failure rather than a transient blip.
static int test_receiver_replication_counter_does_not_wrap(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    int rc = 0;
    RRDHOST *host = localhost;

    uint64_t saved_accounting = rrdhost_receiver_replication_accounting(host);
    rrdhost_receiver_replicating_charts_zero(host);

#ifdef NETDATA_INTERNAL_CHECKS
    size_t refusals_before = __atomic_load_n(&rrdhost_receiver_replication_refusals, __ATOMIC_RELAXED);
#endif

    // This deliberate underflow attempt emits one STREAM REPLAY ERROR ... refused line. The line
    // confirms the guard is working and is not a test failure.
    fprintf(stderr,
            "%s: expecting one STREAM REPLAY ERROR ... refused line; it confirms the guard, "
            "not a test failure\n",
            __FUNCTION__);
    uint32_t after = rrdhost_receiver_replicating_charts_minus_one(host);
    if(after != 0) {
        fprintf(stderr, "%s: an unbalanced release took the receiver replication counter to %u, expected 0\n",
                __FUNCTION__, after);
        rc = 1;
    }

#ifdef NETDATA_INTERNAL_CHECKS
    // Assert the refusal was COUNTED, not just that the counter held. The refusal count is the only
    // observable an over-release leaves behind, and the stress pass asserts it did NOT move - so if
    // the increment were ever dropped that assertion would pass vacuously. This is its positive case.
    size_t refusals = __atomic_load_n(&rrdhost_receiver_replication_refusals, __ATOMIC_RELAXED) - refusals_before;
    if(refusals != 1) {
        fprintf(stderr, "%s: the refused release was counted %zu times, expected exactly 1\n",
                __FUNCTION__, refusals);
        rc = 1;
    }
#endif

    // The guard must be exact for BOTH decrement shapes. A release moves the outstanding half alone,
    // so testing that half is enough for it; the claim's withdrawal moves both, and a cohort of zero
    // with work outstanding must refuse rather than borrow the cohort down to UINT32_MAX. That state
    // is the one the completion helper keeps as its corruption diagnostic, so it must survive intact.
    rrdhost_receiver_replication_accounting_set(host, 0, 1);
    fprintf(stderr, "%s: expecting a second STREAM REPLAY ERROR ... refused line, for the same reason\n",
            __FUNCTION__);
    // The refusal must report the outstanding work it saw, not 0: the claim reads 0 as "nothing left"
    // and would publish RCV_RUNNING while a contribution is still outstanding.
    uint32_t withdraw_remaining = rrdhost_receiver_replication_withdraw(host);
    if(withdraw_remaining != 1) {
        fprintf(stderr, "%s: a refused withdrawal with one outstanding contribution returned %u, expected 1\n",
                __FUNCTION__, withdraw_remaining);
        rc = 1;
    }

    uint64_t empty_cohort = rrdhost_receiver_replication_accounting(host);
    if(empty_cohort != rrdhost_receiver_replication_accounting_pack(0, 1)) {
        fprintf(stderr,
                "%s: a refused withdrawal against an empty cohort left started=%u remaining=%u, expected 0 and 1\n",
                __FUNCTION__, rrdhost_receiver_replication_started_of(empty_cohort),
                rrdhost_receiver_replication_remaining_of(empty_cohort));
        rc = 1;
    }

    rrdhost_receiver_replication_accounting_restore(host, saved_accounting);

    return rc;
}

// Teardown must release a contribution only for a chart that actually holds one, and only once.
//
// The reachable states of a chart's receiver replication are: never claimed (created with
// RECEIVER_REPLICATION_FINISHED set by rrdset_insert_callback), claimed (IN_PROGRESS set, FINISHED
// clear - the only setter is pluginsd_chart_definition_end), and completed or reset (FINISHED set,
// IN_PROGRESS clear). Only the middle state holds a contribution. A teardown release that decrements
// unconditionally, or that infers ownership from something other than the IN_PROGRESS transition it
// wins, consumes a contribution belonging to another chart.
//
// A live claim on a third chart is held throughout, so a stolen release is visible as a drop below it.
static int test_receiver_replication_release_does_not_steal(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;

    RRDSET *owner = rrdset_create_localhost(
        "netdata", "unittest-rcv-repl-owner", "unittest-rcv-repl-owner", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    RRDHOST *host = owner->rrdhost;
    uint32_t before = rrdhost_receiver_replicating_charts(host);
    uint64_t saved_accounting = rrdhost_receiver_replication_accounting(host);

    rrdhost_receiver_replication_claim(owner);

    // (1) never claimed: created with RECEIVER_REPLICATION_FINISHED set, torn down untouched
    RRDSET *never_claimed = rrdset_create_localhost(
        "netdata", "unittest-rcv-repl-fresh", "unittest-rcv-repl-fresh", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    rrdset_free(never_claimed);

    uint32_t after_fresh = rrdhost_receiver_replicating_charts(host);
    if(after_fresh != before + 1) {
        fprintf(stderr,
                "%s: destroying a never-claimed chart moved the counter to %u, expected %u - it consumed another chart's claim\n",
                __FUNCTION__, after_fresh, before + 1);
        rc = 1;
    }

    // (2) claimed and already completed: its contribution was released at completion, so teardown
    //     must not release a second time
    RRDSET *completed = rrdset_create_localhost(
        "netdata", "unittest-rcv-repl-completed", "unittest-rcv-repl-completed", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    rrdhost_receiver_replication_claim(completed);

    rrdhost_receiver_replication_release(completed, 0);

    uint32_t after_completion = rrdhost_receiver_replicating_charts(host);
    if(after_completion != before + 1) {
        fprintf(stderr, "%s: completing replication moved the counter to %u, expected %u\n",
                __FUNCTION__, after_completion, before + 1);
        rc = 1;
    }

    rrdset_free(completed);

    uint32_t after_completed_teardown = rrdhost_receiver_replicating_charts(host);
    if(after_completed_teardown != before + 1) {
        fprintf(stderr,
                "%s: destroying an already-completed chart moved the counter to %u, expected %u - it released twice\n",
                __FUNCTION__, after_completed_teardown, before + 1);
        rc = 1;
    }

    // (3) claimed and still referenced when freed: dictionary_del() only marks a referenced chart
    //     deleted and defers its delete callback until the last reference goes. The reset walk skips
    //     it from then on, so the release must happen in rrdset_free() itself, not later.
    RRDSET *held = rrdset_create_localhost(
        "netdata", "unittest-rcv-repl-held", "unittest-rcv-repl-held", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    rrdhost_receiver_replication_claim(held);

    RRDSET_ACQUIRED *held_ref = rrdset_find_and_acquire(host, rrdset_id(held), true);
    if(!held_ref) {
        fprintf(stderr, "%s: could not acquire the chart to hold a reference on it\n", __FUNCTION__);
        rc = 1;
    }

    rrdset_free(held);

    uint32_t after_held_teardown = rrdhost_receiver_replicating_charts(host);
    if(after_held_teardown != before + 1) {
        fprintf(stderr,
                "%s: freeing a referenced claimed chart left the counter at %u, expected %u - "
                "its release waited for the deferred delete callback\n",
                __FUNCTION__, after_held_teardown, before + 1);
        rc = 1;
    }

    if(held_ref)
        rrdset_acquired_release(held_ref);

    // the owner's claim must have survived all of it, and must be released by its own teardown
    rrdset_free(owner);

    uint32_t after = rrdhost_receiver_replicating_charts(host);
    if(after != before) {
        fprintf(stderr, "%s: destroying the owner left the counter at %u, expected %u\n",
                __FUNCTION__, after, before);
        rc = 1;
    }

    rrdhost_receiver_replication_accounting_restore(host, saved_accounting);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

// The reported receiver-replication completion must be an instance ratio over the connection
// generation's cohort, and must never read 100 while instances are outstanding - the defect that made
// 557 stalled hosts report InReplCompletion = 100% in the field.
//
// Completion is computed from the counters on every read (rrdhost_receiver_replication_completion),
// so this drives a synthetic cohort through the counters directly rather than through the parser.
static int test_receiver_replication_completion_ratio(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    int rc = 0;
    RRDHOST *host = localhost;

    uint64_t saved_accounting = rrdhost_receiver_replication_accounting(host);
    rrdhost_receiver_replication_accounting_set(host, 0, 0);

    struct {
        const char *name;
        uint32_t started;
        uint32_t remaining;
        NETDATA_DOUBLE expected;    // NAN means "expect an explicit unknown"
        uint32_t expected_instances;
    } cases[] = {
        { "idle host, nothing ever claimed",     0,  0,  100.0, 0  },
        { "cohort fully replicated",            10,  0,  100.0, 0  },
        { "cohort just claimed, no progress",   10, 10,    0.0, 10 },
        { "cohort half done",                   10,  5,   50.0, 5  },
        { "one instance left of a large cohort", 4,  1,   75.0, 1  },
        { "outstanding with no cohort",          0,  3,    NAN, 3  },
        { "counters inconsistent",               2,  5,    NAN, 5  },
    };

    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        rrdhost_receiver_replication_accounting_set(host, cases[i].started, cases[i].remaining);

        uint32_t instances = UINT32_MAX;
        NETDATA_DOUBLE got = rrdhost_receiver_replication_completion(host, &instances);

        bool want_unknown = isnan(cases[i].expected);
        if(want_unknown != (bool)isnan(got) || (!want_unknown && got != cases[i].expected)) {
            fprintf(stderr, "%s: '%s' (started=%u remaining=%u) reported %.2f, expected %.2f\n",
                    __FUNCTION__, cases[i].name, cases[i].started, cases[i].remaining,
                    (double)got, (double)cases[i].expected);
            rc = 1;
        }

        if(instances != cases[i].expected_instances) {
            fprintf(stderr, "%s: '%s' reported %u instances, expected %u\n",
                    __FUNCTION__, cases[i].name, instances, cases[i].expected_instances);
            rc = 1;
        }

        // the defect this criterion exists for: 100 must be impossible while work is outstanding
        if(cases[i].remaining && got == 100.0) {
            fprintf(stderr, "%s: '%s' reported 100%% with %u instances outstanding\n",
                    __FUNCTION__, cases[i].name, cases[i].remaining);
            rc = 1;
        }
    }

    // A single chart finishing must not carry the whole host to 100 - that is exactly what the
    // replaced host-level scalar did.
    rrdhost_receiver_replication_accounting_set(host, 100, 99);
    NETDATA_DOUBLE one_of_a_hundred = rrdhost_receiver_replication_completion(host, NULL);
    if(one_of_a_hundred != 1.0) {
        fprintf(stderr, "%s: one chart of a hundred finishing reported %.2f%%, expected 1.00%%\n",
                __FUNCTION__, (double)one_of_a_hundred);
        rc = 1;
    }

    rrdhost_receiver_replication_accounting_restore(host, saved_accounting);

    return rc;
}

// Shared setup for the tests that start from one chart holding the only claim on `localhost`: ALLOC memory
// mode, the accounting word saved and zeroed, a new chart, and its first claim. Returns 1 when that claim
// did not win, as the caller's first failure count. The fixture is armed either way, so the caller MUST
// always call receiver_replication_fixture_end(), which releases the claim, frees the chart and restores both.
struct receiver_replication_fixture {
    RRD_DB_MODE old_default_rrd_memory_mode;
    uint64_t saved_accounting;
    RRDHOST *host;
    RRDSET *st;
};

static int receiver_replication_fixture_begin(
    struct receiver_replication_fixture *f, const char *chart_id, const char *test) {
    f->old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    f->host = localhost;
    f->saved_accounting = rrdhost_receiver_replication_accounting(f->host);
    rrdhost_receiver_replication_accounting_set(f->host, 0, 0);

    f->st = rrdset_create_localhost(
        "netdata", chart_id, chart_id, "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

    if(!rrdhost_receiver_replication_claim(f->st)) {
        fprintf(stderr, "%s: initial claim did not win\n", test);
        return 1;
    }

    return 0;
}

static void receiver_replication_fixture_end(struct receiver_replication_fixture *f) {
    rrdhost_receiver_replication_release(f->st, 0);
    rrdset_free(f->st);
    rrdhost_receiver_replication_accounting_restore(f->host, f->saved_accounting);
    default_rrd_memory_mode = f->old_default_rrd_memory_mode;
}

// A duplicate CHART_DEFINITION_END for an already-replicating chart must withdraw its entire
// speculative contribution. It must not alter either accounting half or the derived snapshot.
static int test_receiver_replication_duplicate_claim_does_not_change_accounting(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    struct receiver_replication_fixture f;
    int rc = receiver_replication_fixture_begin(&f, "unittest-rcv-repl-duplicate", __FUNCTION__);
    RRDHOST *host = f.host;
    RRDSET *st = f.st;

    uint32_t instances_before = UINT32_MAX;
    NETDATA_DOUBLE completion_before = rrdhost_receiver_replication_completion(host, &instances_before);
    uint64_t accounting_before = rrdhost_receiver_replication_accounting(host);

    if(rrdhost_receiver_replication_claim(st)) {
        fprintf(stderr, "%s: duplicate claim won\n", __FUNCTION__);
        rc = 1;
    }

    uint32_t instances_after = UINT32_MAX;
    NETDATA_DOUBLE completion_after = rrdhost_receiver_replication_completion(host, &instances_after);
    uint64_t accounting_after = rrdhost_receiver_replication_accounting(host);

    if(accounting_before != rrdhost_receiver_replication_accounting_pack(1, 1) ||
       accounting_after != accounting_before ||
       rrdhost_receiver_replicating_charts_started(host) != 1 ||
       rrdhost_receiver_replicating_charts(host) != 1 ||
       completion_before != 0.0 || completion_after != completion_before ||
       instances_before != 1 || instances_after != instances_before) {
        fprintf(stderr,
                "%s: duplicate changed accounting=%" PRIu64 "->%" PRIu64
                " started=%u remaining=%u completion=%.2f->%.2f instances=%u->%u; expected 1,1,0.00,1\n",
                __FUNCTION__, accounting_before, accounting_after,
                rrdhost_receiver_replicating_charts_started(host), rrdhost_receiver_replicating_charts(host),
                (double)completion_before, (double)completion_after, instances_before, instances_after);
        rc = 1;
    }

    receiver_replication_fixture_end(&f);
    return rc;
}

// A child sends CHART_DEFINITION_END after every CHART, including an obsolete one. Marking the chart
// obsolete mid-replication MUST keep its claim, so that CHART_DEFINITION_END is a duplicate and does not
// start a second replication while the first one's backfill may still be writing the higher tiers.
static int test_receiver_replication_obsolete_keeps_claim(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    struct receiver_replication_fixture f;
    int rc = receiver_replication_fixture_begin(&f, "unittest-rcv-repl-obsolete", __FUNCTION__);
    RRDHOST *host = f.host;
    RRDSET *st = f.st;

    rrdset_is_obsolete___safe_from_collector_thread(st);

    if(!rrdset_flag_check(st, RRDSET_FLAG_RECEIVER_REPLICATION_IN_PROGRESS) ||
       rrdhost_receiver_replicating_charts(host) != 1) {
        fprintf(stderr, "%s: marking the chart obsolete released its receiver replication (remaining=%u)\n",
                __FUNCTION__, rrdhost_receiver_replicating_charts(host));
        rc = 1;
    }

    if(rrdhost_receiver_replication_claim(st)) {
        fprintf(stderr, "%s: CHART_DEFINITION_END after an obsolete CHART re-claimed the chart\n", __FUNCTION__);
        rc = 1;
    }

    uint64_t accounting = rrdhost_receiver_replication_accounting(host);
    if(accounting != rrdhost_receiver_replication_accounting_pack(1, 1)) {
        fprintf(stderr, "%s: accounting after obsolete mark and duplicate claim is %" PRIu64 ", expected %" PRIu64 "\n",
                __FUNCTION__, accounting, rrdhost_receiver_replication_accounting_pack(1, 1));
        rc = 1;
    }

    rrdset_isnot_obsolete___safe_from_collector_thread(st);
    receiver_replication_fixture_end(&f);
    return rc;
}

// A2b: the ownership invariant under real concurrency.
//
// Two parts. The first pins the exact interleaving the claim-before-publish ordering exists for, using
// the NETDATA_INTERNAL_CHECKS pause hook: a claimer is stopped between its accounting increment and its flag
// publish, a release runs against the same chart while it is stopped, then the claimer is let go. With
// the fix the counter ends balanced; with the claim reordered back to publish-then-increment the
// release would see a published flag with no contribution behind it.
//
// The second is a stress pass - N threads claiming and releasing the same charts - which cannot prove
// an ordering but catches interleavings a hand-written one did not think of.

struct receiver_replication_race_thread {
    ND_THREAD *thread;
    RRDSET *st;
    size_t iterations;
    size_t claims;
};

static void receiver_replication_claim_thread(void *ptr) {
    struct receiver_replication_race_thread *t = ptr;

    for(size_t i = 0; i < t->iterations; i++) {
        if(rrdhost_receiver_replication_claim(t->st))
            t->claims++;

        // Every iteration releases, including one whose claim lost. That is deliberate and is what the
        // refusal assertion rests on: a losing claimer's release can still WIN the flag clear and
        // consume the contribution the winner holds - a legitimate ownership transfer, the same shape
        // as REPLAY_END releasing a chart it never claimed. Only the transition confers ownership, so
        // the counter stays balanced either way, and a release that does not win the clear touches
        // nothing. Releasing only after a won claim would make every release an owned one, drive
        // refusals to trivially zero, and stop exercising ownership under contention at all.
        rrdhost_receiver_replication_release(t->st, 0);
    }
}

#ifdef NETDATA_INTERNAL_CHECKS
static void receiver_replication_paused_claim_thread(void *ptr) {
    struct receiver_replication_race_thread *t = ptr;
    if(rrdhost_receiver_replication_claim(t->st))
        t->claims++;
}
#endif

static int test_receiver_replication_ownership_under_concurrency(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
    RRDHOST *host = localhost;
    uint64_t saved_accounting = rrdhost_receiver_replication_accounting(host);

#ifdef NETDATA_INTERNAL_CHECKS
    // ---- part 1: the deterministic interleaving ------------------------------------------------
    {
        RRDSET *st = rrdset_create_localhost(
            "netdata", "unittest-rcv-repl-race", "unittest-rcv-repl-race", "netdata", NULL,
            "Unit Testing", "x", "unittest", NULL, 1, nd_profile.update_every, RRDSET_TYPE_LINE);

        uint32_t before = rrdhost_receiver_replicating_charts(host);

        struct receiver_replication_race_thread claimer = { .st = st };

        rrdhost_receiver_replication_race_hook_arm(st);
        claimer.thread = nd_thread_create("rcvrepl-race", NETDATA_THREAD_OPTION_DONT_LOG,
                                          receiver_replication_paused_claim_thread, &claimer);

        if(!claimer.thread) {
            fprintf(stderr, "%s: could not create the claimer thread\n", __FUNCTION__);
            rc = 1;
            rrdhost_receiver_replication_race_hook_disarm();
            rrdset_free(st);        // nothing ever ran against it
        }
        else {
            // Wait for it to park between its accounting increment and its flag publish. A timeout is a
            // hard failure, and deliberately so: a claimer that never parks leaves the interleaving
            // this test exists to pin unexercised, and passing on a test that proved nothing is worse
            // than failing. The budget is sized so that lag alone cannot reach it - the claimer does
            // one atomic add before parking, and 60s is far past any scheduling delay a loaded CI
            // runner produces under ASAN in a Debug build.
            bool parked = false;
            for(size_t i = 0; i < 60000 && !parked; i++) {
                parked = rrdhost_receiver_replication_race_hook_is_waiting();
                if(!parked) sleep_usec(1000);
            }

            if(!parked) {
                fprintf(stderr, "%s: the claimer never reached the race window\n", __FUNCTION__);
                rc = 1;
            }
            else {
                // The claimer has incremented but not published. A release now must find no published
                // IN_PROGRESS and therefore release nothing - it must NOT consume the in-flight claim.
                RRDSET_FLAGS old = rrdhost_receiver_replication_release(st, 0);
                if(old & RRDSET_FLAG_RECEIVER_REPLICATION_IN_PROGRESS) {
                    fprintf(stderr, "%s: a release observed IN_PROGRESS while the claim had not published it\n",
                            __FUNCTION__);
                    rc = 1;
                }
            }

            rrdhost_receiver_replication_race_hook_release();

            if(nd_thread_join(claimer.thread) != 0) {
                // The join did not prove the claimer stopped, so it may still hold `st` and may still
                // be parked inside the hook. Leave BOTH alive - disarming clears the hook's chart
                // pointer and rrdset_free() would be a use-after-free. A leaked chart in an already
                // failing test is the cheap outcome here. Return the same way the stress pass does
                // below: continuing would run that pass against a live claimer and end in the
                // accounting restore, which would overwrite whatever the claimer is still doing.
                fprintf(stderr, "%s: could not join the claimer thread - leaving the chart and the hook alive\n",
                        __FUNCTION__);
                default_rrd_memory_mode = old_default_rrd_memory_mode;
                return 1;
            }
            else {
                rrdhost_receiver_replication_race_hook_disarm();

                // The claimer published after our release, so the chart holds exactly one contribution.
                // Release it and the counter must return to where it started - no leak, no double release.
                rrdhost_receiver_replication_release(st, 0);

                uint32_t after = rrdhost_receiver_replicating_charts(host);
                if(after != before) {
                    fprintf(stderr, "%s: after the deterministic race the counter is %u, expected %u\n",
                            __FUNCTION__, after, before);
                    rc = 1;
                }

                rrdset_free(st);
            }
        }
    }
#else
    fprintf(stderr, "%s: deterministic part skipped (needs NETDATA_INTERNAL_CHECKS)\n", __FUNCTION__);
#endif

    // ---- part 2: the stress pass -----------------------------------------------------------------
    {
        // Sized for CI, which runs this suite under ASAN in a Debug build
        // (tests/run-unit-tests.sh). Enough contention to interleave, cheap enough not to matter.
        enum {
            threads_count = 8,
            charts_count = 4,
        };
        const size_t iterations = 500;

        RRDSET *charts[charts_count];
        for(size_t c = 0; c < charts_count; c++) {
            char id[64];
            snprintfz(id, sizeof(id), "unittest-rcv-repl-stress-%zu", c);
            charts[c] = rrdset_create_localhost(
                "netdata", id, id, "netdata", NULL, "Unit Testing", "x", "unittest", NULL, 1,
                nd_profile.update_every, RRDSET_TYPE_LINE);
        }

        uint32_t before = rrdhost_receiver_replicating_charts(host);
#ifdef NETDATA_INTERNAL_CHECKS
        size_t refusals_before = __atomic_load_n(&rrdhost_receiver_replication_refusals, __ATOMIC_RELAXED);
#endif

        struct receiver_replication_race_thread t[threads_count];
        size_t created = 0;
        for(size_t i = 0; i < threads_count; i++) {
            t[i] = (struct receiver_replication_race_thread){
                .st = charts[i % charts_count], .iterations = iterations };
            t[i].thread = nd_thread_create("rcvrepl-stress", NETDATA_THREAD_OPTION_DONT_LOG,
                                           receiver_replication_claim_thread, &t[i]);
            if(!t[i].thread) {
                fprintf(stderr, "%s: could not create stress worker %zu of %zu\n",
                        __FUNCTION__, i + 1, (size_t)threads_count);
                rc = 1;
                break;
            }
            created++;
        }

        size_t claims = 0;
        bool all_joined = true;
        for(size_t i = 0; i < created; i++) {
            if(nd_thread_join(t[i].thread) != 0) {
                fprintf(stderr, "%s: could not join stress worker %zu\n", __FUNCTION__, i + 1);
                all_joined = false;
                rc = 1;
                continue;
            }
            claims += t[i].claims;
        }

        if(!all_joined) {
            // A worker may still be claiming and releasing against these charts: every assertion below
            // would read a moving counter, and rrdset_free() would be a use-after-free. Leak the charts,
            // and leave the host accounting alone - a live worker would fight the restore anyway.
            default_rrd_memory_mode = old_default_rrd_memory_mode;
            return 1;
        }

        // A LEAKED contribution leaves the counter high, and this catches it.
        uint32_t after = rrdhost_receiver_replicating_charts(host);
        if(after != before) {
            fprintf(stderr,
                    "%s: after %zu threads x %zu iterations the counter is %u, expected %u (%zu claims won)\n",
                    __FUNCTION__, (size_t)threads_count, iterations, after, before, claims);
            rc = 1;
        }

#ifdef NETDATA_INTERNAL_CHECKS
        // An OVER-release cannot be caught by the counter: rrdhost_receiver_replicating_charts_decrement()
        // refuses to go below zero, which is precisely what keeps the counter on its baseline and hides
        // the fault. The refusal count is the only observable, so assert on it.
        size_t refusals = __atomic_load_n(&rrdhost_receiver_replication_refusals, __ATOMIC_RELAXED)
                          - refusals_before;
        if(refusals) {
            fprintf(stderr, "%s: %zu release(s) were refused as unowned - the invariant broke under contention\n",
                    __FUNCTION__, refusals);
            rc = 1;
        }
#endif

        // Cleanup is deliberately after the leak and refusal assertions, so it cannot erase a failure
        // this stress pass is meant to detect. Its own releases are still checked below: a refusal
        // here is the same over-release the pass hunts, just discovered one step later.
        for(size_t c = 0; c < charts_count; c++)
            rrdhost_receiver_replication_release(charts[c], 0);

#ifdef NETDATA_INTERNAL_CHECKS
        refusals = __atomic_load_n(&rrdhost_receiver_replication_refusals, __ATOMIC_RELAXED) - refusals_before;
        if(refusals) {
            fprintf(stderr, "%s: %zu release(s) were refused as unowned, including cleanup - the invariant broke\n",
                    __FUNCTION__, refusals);
            rc = 1;
        }
#endif

        if(!claims) {
            fprintf(stderr, "%s: no thread ever won a claim - the stress pass proved nothing\n",
                    __FUNCTION__);
            rc = 1;
        }

        for(size_t c = 0; c < charts_count; c++)
            rrdset_free(charts[c]);
    }

    rrdhost_receiver_replication_accounting_restore(host, saved_accounting);
    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static int test_inicfg_double_values(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    // NETDATA_DOUBLE values are formatted into fixed size buffers before being stored.
    // Huge magnitudes must not be silently truncated into a completely different number.
    // 1e92 is the largest magnitude whose fixed-point form still fits; 1e93 is the first that does not.
    static const NETDATA_DOUBLE values[] = { 1.5, -0.25, 123456.789, 1e30, 1e92, 1e93, 1e100, -1e100 };
    struct config cfg = APPCONFIG_INITIALIZER;
    int rc = 0;

    for(size_t i = 0; i < sizeof(values) / sizeof(values[0]); i++) {
        NETDATA_DOUBLE value = values[i];
        char name[64];

        // the default value must survive the round-trip through the config
        snprintfz(name, sizeof(name), "default %zu", i);
        NETDATA_DOUBLE got = inicfg_get_double(&cfg, "unittest doubles", name, value);
        if(!isfinite(got) || fabsndd(got - value) > fabsndd(value) * (NETDATA_DOUBLE)0.000001) {
            fprintf(stderr, "%s: default " NETDATA_DOUBLE_FORMAT_G " returned " NETDATA_DOUBLE_FORMAT_G "\n",
                    __FUNCTION__, value, got);
            rc = 1;
        }

        // and so must a value that was set
        snprintfz(name, sizeof(name), "set %zu", i);
        inicfg_set_double(&cfg, "unittest doubles", name, value);
        got = inicfg_get_double(&cfg, "unittest doubles", name, (NETDATA_DOUBLE)0.0);
        if(!isfinite(got) || fabsndd(got - value) > fabsndd(value) * (NETDATA_DOUBLE)0.000001) {
            fprintf(stderr, "%s: set " NETDATA_DOUBLE_FORMAT_G " returned " NETDATA_DOUBLE_FORMAT_G "\n",
                    __FUNCTION__, value, got);
            rc = 1;
        }
    }

    // a value whose fixed-point form fills the buffer exactly must be kept in fixed-point
    // (the internal buffer is 100 bytes, so 99 characters is an exact fit, not a truncation)
    const size_t exact_fit_len = 99;
    inicfg_set_double(&cfg, "unittest doubles", "exact fit", (NETDATA_DOUBLE)1e92);
    const char *stored = inicfg_get(&cfg, "unittest doubles", "exact fit", "");
    size_t stored_len = strnlen(stored, exact_fit_len + 1);
    if(stored_len != exact_fit_len || strchr(stored, 'e') || strchr(stored, 'E')) {
        fprintf(stderr, "%s: exact fit stored as '%s' (%zu chars), expected %zu fixed-point characters\n",
                __FUNCTION__, stored, stored_len, exact_fit_len);
        rc = 1;
    }

    // one character more does not fit, so it must switch to the exponential format
    inicfg_set_double(&cfg, "unittest doubles", "truncated", (NETDATA_DOUBLE)1e93);
    stored = inicfg_get(&cfg, "unittest doubles", "truncated", "");
    if(!strchr(stored, 'e') && !strchr(stored, 'E')) {
        fprintf(stderr, "%s: too long value stored as '%s', expected the exponential format\n",
                __FUNCTION__, stored);
        rc = 1;
    }

    inicfg_free(&cfg);
    return rc;
}

static bool inicfg_section_dump_cb(void *data, const char *name, const char *value) {
    BUFFER *wb = data;
    buffer_sprintf(wb, "%s%s=%s", buffer_strlen(wb) ? "," : "", name, value);
    return false;
}

static int inicfg_section_check(struct config *cfg, const char *section, const char *expected, const char *step) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    inicfg_foreach_value_in_section(cfg, section, inicfg_section_dump_cb, wb);
    if(strcmp(buffer_tostring(wb), expected) != 0) {
        fprintf(stderr, "test_inicfg_section_reload: %s: [%s] is '%s', expected '%s'\n",
                step, section, buffer_tostring(wb), expected);
        return 1;
    }
    return 0;
}

// rewrites the fixture mkstemp() created; never creates a file, so a missing fixture is a failure
static int inicfg_section_write_file(const char *filename, const char *contents) {
    int fd = open(filename, O_WRONLY | O_TRUNC);
    FILE *fp = (fd == -1) ? NULL : fdopen(fd, "w");
    if(!fp) {
        if(fd != -1)
            close(fd);
        fprintf(stderr, "test_inicfg_section_reload: cannot write '%s'\n", filename);
        return 1;
    }
    bool written = fputs(contents, fp) >= 0;
    if(fclose(fp) != 0 || !written) {
        fprintf(stderr, "test_inicfg_section_reload: cannot write '%s'\n", filename);
        return 1;
    }
    return 0;
}

static int test_inicfg_section_reload(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    // reloading one section (as reload-labels does) must leave it exactly as the file has it now,
    // and must not touch the other sections
    const char *tmpdir = getenv("TMPDIR");
    if(!tmpdir || !*tmpdir)
        tmpdir = P_tmpdir;

    char filename[FILENAME_MAX + 1];
    snprintfz(filename, sizeof(filename), "%s/netdata-unittest-inicfg-XXXXXX", tmpdir);
    int fd = mkstemp(filename);
    if(fd == -1) {
        fprintf(stderr, "%s: cannot create the fixture in '%s'\n", __FUNCTION__, tmpdir);
        return 1;
    }
    close(fd);

    // never created, so loading it fails
    char missing[FILENAME_MAX + 1];
    snprintfz(missing, sizeof(missing), "%s.missing", filename);

    struct config cfg = APPCONFIG_INITIALIZER;
    int rc = 0;

    rc += inicfg_section_write_file(filename, "[target]\na = 1\nb = 2\n[other]\nx = 1\n");
    inicfg_load(&cfg, filename, 0, NULL);
    rc += inicfg_section_check(&cfg, "target", "a=1,b=2", "full load");

    rc += inicfg_section_write_file(filename, "[target]\na = 1\n[other]\nx = 2\n");
    inicfg_load(&cfg, filename, 1, "target");
    rc += inicfg_section_check(&cfg, "target", "a=1", "option removed");
    rc += inicfg_section_check(&cfg, "other", "x=1", "option removed");

    rc += inicfg_section_write_file(filename, "[target]\na = 1\n[other]\nx = 2\n[target]\nc = 3\n");
    inicfg_load(&cfg, filename, 1, "target");
    rc += inicfg_section_check(&cfg, "target", "a=1,c=3", "section repeated");

    if(inicfg_load(&cfg, missing, 1, "target")) {
        fprintf(stderr, "%s: loading a missing file succeeded\n", __FUNCTION__);
        rc++;
    }
    rc += inicfg_section_check(&cfg, "target", "a=1,c=3", "file missing");

    rc += inicfg_section_write_file(filename, "[other]\nx = 2\n");
    inicfg_load(&cfg, filename, 1, "target");
    rc += inicfg_section_check(&cfg, "target", "", "section removed");
    rc += inicfg_section_check(&cfg, "other", "x=1", "section removed");

    unlink(filename);
    inicfg_free(&cfg);
    return rc ? 1 : 0;
}

static int test_rrdr_relative_window_extreme_values(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    const time_t maximum = (time_t)(((uintmax_t)1 << (sizeof(time_t) * CHAR_BIT - 1)) - 1);
    const time_t minimum = -maximum - 1;
    int errors = 0;

#define RRDR_WINDOW_CHECK(condition, message) do {                                  \
        if(!(condition)) {                                                          \
            fprintf(stderr, "%s: %s\n", __FUNCTION__, (message));                \
            errors++;                                                               \
        }                                                                            \
    } while(0)

    RRDR_WINDOW_CHECK(rrdr_relative_window_value_is_relative(-API_RELATIVE_TIME_MAX),
                      "negative relative boundary was classified as absolute");
    RRDR_WINDOW_CHECK(rrdr_relative_window_value_is_relative(API_RELATIVE_TIME_MAX),
                      "positive relative boundary was classified as absolute");
    RRDR_WINDOW_CHECK(!rrdr_relative_window_value_is_relative(-API_RELATIVE_TIME_MAX - 1),
                      "value below the relative boundary was classified as relative");
    RRDR_WINDOW_CHECK(!rrdr_relative_window_value_is_relative(API_RELATIVE_TIME_MAX + 1),
                      "value above the relative boundary was classified as relative");
    RRDR_WINDOW_CHECK(!rrdr_relative_window_value_is_relative(minimum),
                      "minimum time_t was classified as relative");
    RRDR_WINDOW_CHECK(!rrdr_relative_window_value_is_relative(maximum),
                      "maximum time_t was classified as relative");

    struct {
        time_t after;
        time_t before;
        bool absolute;
        const char *name;
    } query_wrapper_cases[] = {
        { .after = -300, .before = -60, .absolute = false, .name = "relative" },
        { .after = 0, .before = 0, .absolute = false, .name = "default" },
        { .after = -300, .before = maximum, .absolute = false, .name = "mixed" },
        { .after = maximum - 100, .before = maximum, .absolute = true, .name = "future absolute" },
        { .after = minimum, .before = maximum, .absolute = true, .name = "extreme absolute" },
    };

    for(size_t i = 0; i < _countof(query_wrapper_cases); i++) {
        time_t after = query_wrapper_cases[i].after;
        time_t before = query_wrapper_cases[i].before;
        bool absolute = rrdr_relative_window_to_absolute_query(&after, &before, NULL, true);

        if(absolute != query_wrapper_cases[i].absolute) {
            fprintf(stderr, "%s: query wrapper misclassified %s window as %s\n", __FUNCTION__,
                    query_wrapper_cases[i].name, absolute ? "absolute" : "relative");
            errors++;
        }
    }

    {
        const time_t now = 2000000000;
        time_t after = -300;
        time_t before = -60;
        bool relative = rrdr_relative_window_to_absolute(&after, &before, now);

        RRDR_WINDOW_CHECK(relative, "ordinary relative window was classified as absolute");
        RRDR_WINDOW_CHECK(before == now - 60, "ordinary relative before changed");
        RRDR_WINDOW_CHECK(after == now - 60 - 300 + 1, "ordinary relative after changed");
    }

    {
        time_t after = minimum + 100;
        time_t before = maximum;
        bool relative = rrdr_relative_window_to_absolute(&after, &before, maximum - 1);

        RRDR_WINDOW_CHECK(!relative, "absolute future window was classified as relative");
        RRDR_WINDOW_CHECK(before == maximum - 1, "future before was not shifted to now");
        RRDR_WINDOW_CHECK(after == minimum + 99, "wide intermediate changed a representable shifted after");
    }

    {
        time_t after = -3;
        time_t before = minimum + 1;
        bool relative = rrdr_relative_window_to_absolute(&after, &before, 123);

        RRDR_WINDOW_CHECK(relative, "mixed relative window was classified as absolute");
        RRDR_WINDOW_CHECK(before == minimum + 1, "absolute before changed without a future shift");
        RRDR_WINDOW_CHECK(after == minimum, "unrepresentable relative after did not saturate to time_t minimum");
    }

    {
        time_t after = maximum;
        time_t before = minimum;
        bool relative = rrdr_relative_window_to_absolute(&after, &before, 123);

        RRDR_WINDOW_CHECK(!relative, "extreme absolute window was classified as relative");
        RRDR_WINDOW_CHECK(before == 123, "extreme future before was not shifted to now");
        RRDR_WINDOW_CHECK(after == minimum, "unrepresentable future shift did not saturate to time_t minimum");
    }

    {
        time_t after = -1;
        time_t before = -1;
        bool relative = rrdr_relative_window_to_absolute(&after, &before, minimum);

        RRDR_WINDOW_CHECK(relative, "minimum-now relative window was classified as absolute");
        RRDR_WINDOW_CHECK(before == minimum, "minimum-now before did not saturate");
        RRDR_WINDOW_CHECK(after == minimum, "minimum-now after did not saturate");
    }

    {
        time_t after = minimum;
        time_t before = maximum;
        time_t now;
        bool absolute = rrdr_relative_window_to_absolute_query(&after, &before, &now, false);
        time_t minimum_query_time = now - (10 * 365 * 86400);

        RRDR_WINDOW_CHECK(absolute, "query wrapper changed absolute classification");
        RRDR_WINDOW_CHECK(before == now, "query wrapper changed shifted before");
        RRDR_WINDOW_CHECK(after == minimum_query_time, "query wrapper did not apply its existing lower clamp");
    }

#undef RRDR_WINDOW_CHECK

    return errors;
}

static int test_query_memory_estimate(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    int errors = 0;

#define QUERY_MEMORY_CHECK(condition, message) do {                                 \
        if(!(condition)) {                                                          \
            fprintf(stderr, "%s: %s\n", __FUNCTION__, (message));                   \
            errors++;                                                               \
        }                                                                           \
    } while(0)

    struct {
        const char *name;
        size_t points;
        uint32_t dimensions;
        bool expect_zero;
        bool expect_saturated;
    } tests[] = {
        { "no points",          0,      10,         true,  false },
        { "no dimensions",      100,    0,          true,  false },
        { "small query",        600,    10,         false, false },
        { "wide query",         86400,  10000,      false, false },
        // points x dimensions must saturate, not overflow into a small number and
        // certainly not reach the fatal overflow guards inside ONEWAYALLOC
        { "overflow saturates", SIZE_MAX, UINT32_MAX, false, true },
    };

    uint64_t small = 0, wide = 0;

    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        QUERY_TARGET qt = (QUERY_TARGET){ 0 };
        qt.request.version = 1;
        qt.window.points = tests[i].points;
        qt.query.used = tests[i].dimensions;

        uint64_t bytes = query_memory_estimate(&qt);

        if(tests[i].expect_zero)
            QUERY_MEMORY_CHECK(bytes == 0, tests[i].name);
        else
            QUERY_MEMORY_CHECK(bytes > 0, tests[i].name);

        if(tests[i].expect_saturated)
            QUERY_MEMORY_CHECK(bytes == UINT64_MAX, "an overflowing query must saturate");

        if(strcmp(tests[i].name, "small query") == 0) small = bytes;
        if(strcmp(tests[i].name, "wide query") == 0) wide = bytes;
    }

    QUERY_MEMORY_CHECK(wide > small, "a wider query must estimate more memory");

    // a v1 query keeps every metric: its cost must scale with points x dimensions
    {
        QUERY_TARGET a = (QUERY_TARGET){ 0 }, b = (QUERY_TARGET){ 0 };
        a.request.version = b.request.version = 1;
        a.window.points = 1000; a.query.used = 10;
        b.window.points = 2000; b.query.used = 10;
        QUERY_MEMORY_CHECK(query_memory_estimate(&b) > query_memory_estimate(&a),
                           "doubling points must increase the estimate");

        b.window.points = 1000; b.query.used = 20;
        QUERY_MEMORY_CHECK(query_memory_estimate(&b) > query_memory_estimate(&a),
                           "doubling dimensions must increase the estimate");
    }

    // a v2 query starts with a one-column scratch RRDR: it must not be charged
    // points x metrics up front (its group-by RRDRs are reserved once their width is known)
    {
        QUERY_TARGET v1 = (QUERY_TARGET){ 0 }, v2 = (QUERY_TARGET){ 0 };
        v1.request.version = 1; v2.request.version = 2;
        v1.window.points = v2.window.points = 500;
        v1.query.used = v2.query.used = 20000;

        const uint64_t e1 = query_memory_estimate(&v1), e2 = query_memory_estimate(&v2);
        QUERY_MEMORY_CHECK(e2 > 0 && e2 * 50 < e1,
                           "a v2 query must not be estimated as points x all its metrics");

        // but it still pays for its group-by entries table, per metric
        QUERY_MEMORY_CHECK(e2 >= (uint64_t)v2.query.used * (2 * sizeof(size_t) + 5 * sizeof(void *) + sizeof(uint64_t)),
                           "a v2 query must count its group-by entries");
    }

    // a group-by RRDR with one point must cover what it allocates per dimension: one cell
    // (v/o/ar) plus gbc, arc, vh and hgbc (all present on a final percentage pass), od/di/dn/du,
    // dview, dqp, dp, dgbc, dgbs, dl, result_units and the two finalization counters
    {
        const uint64_t dimensions = 1000000;
        const uint64_t per_dimension =
            2 * sizeof(NETDATA_DOUBLE) + sizeof(RRDR_VALUE_FLAGS) + sizeof(uint32_t) +
            sizeof(uint32_t) + sizeof(NETDATA_DOUBLE) + sizeof(uint32_t) + // arc, vh, hgbc
            sizeof(RRDR_DIMENSION_FLAGS) + 3 * sizeof(STRING *) +
            2 * sizeof(STORAGE_POINT) + 3 * sizeof(uint32_t) + sizeof(DICTIONARY *) + sizeof(STRING *) +
            2 * sizeof(uint32_t); // finalization's expected_gbc and expected_hgbc

        QUERY_MEMORY_CHECK(query_memory_group_by_rrdr_bytes(dimensions, 1) >= dimensions * per_dimension,
                           "a one-point group-by RRDR must count its per-dimension arrays");
        QUERY_MEMORY_CHECK(query_memory_group_by_rrdr_bytes(10, 2000) > query_memory_group_by_rrdr_bytes(10, 1000),
                           "a group-by RRDR must grow with points");
        QUERY_MEMORY_CHECK(query_memory_group_by_rrdr_bytes(UINT64_MAX, UINT64_MAX) == UINT64_MAX,
                           "an overflowing group-by RRDR must saturate");
    }

    // the cardinality fold: a second RRDR as wide as the limit, plus 36 bytes per source dimension
    {
        QUERY_MEMORY_CHECK(query_memory_cardinality_fold_bytes(100000, 10, 1) >= 100000ULL * 36,
                           "the fold must count its per-source-dimension temporaries");
        QUERY_MEMORY_CHECK(query_memory_cardinality_fold_bytes(100, 10, 1000) >= query_memory_group_by_rrdr_bytes(10, 1000),
                           "the fold must count the folded RRDR");
    }

    // the response is sized from the result: a result without rows carries only its metadata,
    // whatever the request asked for
    {
        QUERY_TARGET qt = (QUERY_TARGET){ 0 };
        qt.request.format = DATASOURCE_JSON2;
        qt.window.points = 86400;
        qt.query.used = 10000;

        const uint64_t full = query_memory_output_estimate(&qt, 86400, 10000);
        const uint64_t empty = query_memory_output_estimate(&qt, 0, 10000);
        QUERY_MEMORY_CHECK(empty > 0 && empty == query_memory_output_estimate(&qt, 0, 1),
                           "a response without rows must still count its metadata, and only that");
        QUERY_MEMORY_CHECK(empty * 1000 < full,
                           "a response without rows must not be charged the requested rows");
        QUERY_MEMORY_CHECK(query_memory_output_estimate(&qt, 600, 10000) < full,
                           "a response must grow with its rows");

        // wrapped json with anomaly rates writes every row twice
        qt.request.format = DATASOURCE_JSON;
        const uint64_t metadata = query_memory_output_estimate(&qt, 0, 10000);
        const uint64_t once = query_memory_output_estimate(&qt, 600, 10000) - metadata;
        qt.window.options = RRDR_OPTION_JSON_WRAP | RRDR_OPTION_RETURN_JWAR;
        const uint64_t twice = query_memory_output_estimate(&qt, 600, 10000) - metadata;
        QUERY_MEMORY_CHECK(twice > once * 3 / 2,
                           "wrapped json with anomaly rates must count its rows twice");
    }

    QUERY_MEMORY_CHECK(query_memory_estimate(NULL) == 0, "a NULL query target must estimate zero");

#undef QUERY_MEMORY_CHECK

    return errors;
}

// What is reserved beyond the arrays of the query targets. Targets keep their reservation while they are pooled,
// so with no query running this must be zero: positive is a leak, negative is a double release.
static int64_t query_memory_unbalanced_bytes(void) {
    return (int64_t)query_memory_in_flight_bytes() -
           (int64_t)__atomic_load_n(&netdata_buffers_statistics.query_targets_size, __ATOMIC_RELAXED);
}

// fixed limits, not resized with the system memory, and no free-RAM floor
static void query_memory_unittest_limits(uint64_t max_total, uint64_t max_query) {
    query_memory_budget_init(0, 0, false, max_total, false, max_query, false);
}

// Every reservation is given back exactly once, wherever the budget refuses the query.
static int test_query_memory_reservations_balance(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
#define QMB_CHECK(cond, name, msg) do { if(!(cond)) { fprintf(stderr, "%s: %s: %s\n", __FUNCTION__, name, msg); rc = 1; } } while(0)

    const uint64_t plenty = 1024ULL * 1024 * 1024;
    const time_t base_s = 200000000;
    const size_t dimensions = 5;

    RRDSET *st = rrdset_create_localhost(
        "netdata", "unittest-query-memory", "unittest-query-memory", "netdata", NULL,
        "Unit Testing", "x", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
    for(size_t d = 0; d < dimensions; d++) {
        char id[16];
        snprintfz(id, sizeof(id), "d%zu", d);
        RRDDIM *rd = rrddim_add(st, id, NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        for(size_t at = 0; at < 10; at++)
            unittest_storage_engine_store_metric(
                rd->tiers[0].sch, (base_s + (time_t)at) * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);
    }

    const QUERY_TARGET_REQUEST request_v1 = {
        .version = 1,
        .st = st,
        .after = base_s,
        .before = base_s + 9,
        .points = 2,
        .format = DATASOURCE_JSON,
        .time_group_method = RRDR_GROUPING_AVERAGE,
        .query_source = QUERY_SOURCE_UNITTEST,
        .priority = STORAGE_PRIORITY_SYNCHRONOUS,
    };

    QUERY_TARGET_REQUEST request_v2 = request_v1;
    request_v2.version = 2;
    request_v2.format = DATASOURCE_JSON2;
    request_v2.group_by[0].group_by = RRDR_GROUP_BY_DIMENSION;
    request_v2.group_by[0].aggregation = RRDR_GROUP_BY_FUNCTION_AVERAGE;
    request_v2.cardinality_limit = 2;

    QMB_CHECK(query_memory_unbalanced_bytes() == 0, "start", "reservations are held with no query running");

    // The limits are set after the target is built, to exactly what the parts before the refused one need.
    enum { FITS, BUDGET_OFF, REFUSED_TOTAL, REFUSED_RESULT, REFUSED_GROUPING, REFUSED_FOLD };
    const struct {
        const char *name;
        bool v2;
        int limit;
    } queries[] = {
        { "v1 fits",                    false, FITS },
        { "v2 fits",                    true,  FITS },
        { "v1 without a budget",        false, BUDGET_OFF },
        { "v2 without a budget",        true,  BUDGET_OFF },
        { "refused by the total limit", false, REFUSED_TOTAL },
        { "v1 result refused",          false, REFUSED_RESULT },
        { "v2 result refused",          true,  REFUSED_RESULT },
        { "grouping refused",           true,  REFUSED_GROUPING },
        { "cardinality fold refused",   true,  REFUSED_FOLD },
    };

    for(size_t i = 0; i < _countof(queries); i++) {
        const char *name = queries[i].name;
        const bool refused = queries[i].limit >= REFUSED_TOTAL;

        query_memory_unittest_limits(plenty, plenty);
        QUERY_TARGET_REQUEST request = queries[i].v2 ? request_v2 : request_v1;
        QUERY_TARGET *qt = query_target_create(&request);
        QMB_CHECK(qt && qt->query.used == dimensions, name, "the chart was not queried");
        if(!qt) continue;

        const uint64_t result = query_target_memory_bytes(qt) + query_memory_estimate(qt);
        const uint64_t grouping = query_memory_group_by_rrdr_bytes(dimensions, qt->window.points);

        switch(queries[i].limit) {
            case BUDGET_OFF:       query_memory_unittest_limits(0, 0); break;
            case REFUSED_TOTAL:    query_memory_unittest_limits(query_memory_in_flight_bytes() + query_memory_estimate(qt) - 1, 0); break;
            case REFUSED_RESULT:   query_memory_unittest_limits(plenty, result - 1); break;
            case REFUSED_GROUPING: query_memory_unittest_limits(plenty, result); break;
            case REFUSED_FOLD:     query_memory_unittest_limits(plenty, result + grouping); break;
            default: break;
        }

        const uint64_t rejections = query_memory_rejections();
        ONEWAYALLOC *owa = onewayalloc_create(0);
        RRDR *r = rrd2rrdr(owa, qt);
        QMB_CHECK(r, name, "no result");
        QMB_CHECK(r && !!(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY) == refused, name,
                  refused ? "the query was not refused" : "the query was refused");
        QMB_CHECK(!r || refused || r->d == (queries[i].v2 ? request_v2.cardinality_limit : dimensions), name,
                  "unexpected number of dimensions in the result");
        QMB_CHECK(query_memory_rejections() - rejections == (refused ? 1 : 0), name, "the refusal was not counted once");
        QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "the query did not return exactly what it reserved");

        rrdr_free(owa, r);
        query_target_release(qt);
        onewayalloc_destroy(owa);
        QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "releasing the target did not return exactly what it reserved");
    }

    // the response is reserved in the same admission as the result, and released with it
    for(size_t i = 0; i < 4; i++) {
        const bool v2 = i & 1, refused = i & 2;
        const char *name = refused ? (v2 ? "v2 response refused" : "v1 response refused") : (v2 ? "v2 response" : "v1 response");

        query_memory_unittest_limits(plenty, plenty);
        QUERY_TARGET_REQUEST request = v2 ? request_v2 : request_v1;
        request.cardinality_limit = 0;
        QUERY_TARGET *qt = query_target_create(&request);
        QMB_CHECK(qt, name, "the chart was not queried");
        if(!qt) continue;

        if(refused)
            query_memory_unittest_limits(plenty, query_target_memory_bytes(qt) + query_memory_estimate(qt) +
                                                 (v2 ? query_memory_group_by_rrdr_bytes(dimensions, qt->window.points) : 0));

        ONEWAYALLOC *owa = onewayalloc_create(0);
        CLEAN_BUFFER *wb = buffer_create(0, NULL);
        int code = data_query_execute(owa, wb, qt, NULL);
        QMB_CHECK(code == (refused ? HTTP_RESP_SERVICE_UNAVAILABLE : HTTP_RESP_OK), name, "unexpected response code");
        QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "the response did not return exactly what it reserved");
        query_target_release(qt);
        onewayalloc_destroy(owa);
        QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "releasing the target did not return exactly what it reserved");
    }

    // a target refused while it is built: a pooled one may already have the room, but every refused
    // target gives its arrays back, so the pool runs out of those
    {
        const char *name = "target refused";
        bool build_refused = false;

        query_memory_unittest_limits(plenty, 1);
        for(size_t i = 0; i < 1000 && !build_refused; i++) {
            QUERY_TARGET_REQUEST request = request_v1;
            QUERY_TARGET *qt = query_target_create(&request);
            if(!qt) break;
            build_refused = qt->internal.cancelled == QUERY_TARGET_CANCEL_OUT_OF_MEMORY;

            ONEWAYALLOC *owa = onewayalloc_create(0);
            RRDR *r = rrd2rrdr(owa, qt);
            QMB_CHECK(r && (r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY), name, "the query was not refused");
            rrdr_free(owa, r);
            query_target_release(qt);
            onewayalloc_destroy(owa);
            QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "the target did not return exactly what it reserved");
        }
        QMB_CHECK(build_refused, name, "no target was refused while it was built");
    }

    // the admission itself: what it holds, a refused growth, a budget turned off under it, a second release
    {
        const char *name = "admission";

        query_memory_unittest_limits(plenty, plenty);
        QUERY_TARGET_REQUEST request = request_v1;
        QUERY_TARGET *qt = query_target_create(&request);
        QUERY_MEMORY_ADMISSION adm;
        QMB_CHECK(qt && query_memory_admit(qt, &adm), name, "the query was not admitted");
        if(qt) {
            const int64_t estimate = (int64_t)query_memory_estimate(qt);
            QMB_CHECK(query_memory_unbalanced_bytes() == estimate, name, "the estimate is not what was reserved");
            QMB_CHECK(query_memory_admission_grow(&adm, 1000, qt->id, "unittest"), name, "a growth that fits was refused");
            QMB_CHECK(!query_memory_admission_grow(&adm, plenty, qt->id, "unittest"), name, "a growth over the limit was not refused");
            QMB_CHECK(query_memory_unbalanced_bytes() == estimate + 1000, name, "a refused growth changed the reservation");

            query_memory_unittest_limits(0, 0);
            query_memory_admission_done(&adm);
            QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "a budget turned off kept the reservation");
            query_memory_admission_done(&adm);
            QMB_CHECK(query_memory_unbalanced_bytes() == 0, name, "a second release returned more than was reserved");
        }
        query_target_release(qt);
    }

#undef QMB_CHECK

    // back to the limits of an agent without configuration
    {
        OS_SYSTEM_MEMORY sm = os_system_memory();
        const uint64_t ram_total = OS_SYSTEM_MEMORY_OK(sm) ? sm.ram_total_bytes : 0;
        uint64_t reserve, max_total, max_query;
        query_memory_budget_defaults(ram_total, &reserve, &max_total, &max_query);
        query_memory_budget_init(ram_total, reserve, true, max_total, true, max_query, true);
    }

    rrdset_free(st);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

static void query_window_test_target_init(
    QUERY_TARGET *qt, time_t after, time_t before, size_t points, time_t resampling_time,
    RRDR_TIME_GROUPING grouping, RRDR_OPTIONS options, time_t update_every) {
    *qt = (QUERY_TARGET){
        .request = {
            .after = after,
            .before = before,
            .points = points,
            .resampling_time = resampling_time,
            .time_group_method = grouping,
        },
        .window = {
            .options = options,
            .after = after,
            .before = before,
        },
        .db = {
            .first_time_s = 1000000000,
            .last_time_s = 1000000600,
            .minimum_latest_update_every_s = update_every,
        },
    };
    snprintfz(qt->id, sizeof(qt->id) - 1, "query-window-unittest");
}

static int test_query_window_resampling_boundaries(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    const time_t maximum = (time_t)(((uintmax_t)1 << (sizeof(time_t) * CHAR_BIT - 1)) - 1);
    int errors = 0;

#define QUERY_WINDOW_CHECK(condition, message) do {                                 \
        if(!(condition)) {                                                          \
            fprintf(stderr, "%s: %s\n", __FUNCTION__, (message));                \
            errors++;                                                               \
        }                                                                            \
    } while(0)

    for(RRDR_TIME_GROUPING grouping = RRDR_GROUPING_AVERAGE;
        grouping < RRDR_GROUPING_SENTINEL; grouping++) {
        QUERY_TARGET qt;
        query_window_test_target_init(
            &qt, 1000000001, 1000000600, 10, 60, grouping, RRDR_OPTION_NOT_ALIGNED, 1);

        QUERY_WINDOW_CHECK(query_target_calculate_window(&qt), "valid grouping mode was rejected");
        QUERY_WINDOW_CHECK(qt.window.time_group_method == grouping, "grouping mode changed");
        QUERY_WINDOW_CHECK(qt.window.after == 1000000001 && qt.window.before == 1000000600,
                           "unaligned resampling window changed");
        QUERY_WINDOW_CHECK(qt.window.points == 10 && qt.window.group == 60,
                           "unaligned resampling point layout changed");
        QUERY_WINDOW_CHECK(qt.window.resampling_group == 60 && qt.window.resampling_divisor == 1.0,
                           "unaligned resampling ratio changed");
    }

    {
        QUERY_TARGET qt;
        query_window_test_target_init(&qt, 1000000001, 1000000600, 10, 60, RRDR_GROUPING_AVERAGE, 0, 1);
        QUERY_WINDOW_CHECK(query_target_calculate_window(&qt), "valid aligned window was rejected");
        QUERY_WINDOW_CHECK(qt.window.after == 1000000021 && qt.window.before == 1000000620,
                           "aligned resampling endpoints changed");
        QUERY_WINDOW_CHECK(qt.window.points == 10 && qt.window.group == 60,
                           "aligned resampling point layout changed");
    }

    {
        QUERY_TARGET qt;
        query_window_test_target_init(
            &qt, 1000000001, 1000000600, 10, 60, RRDR_GROUPING_AVERAGE,
            RRDR_OPTION_NATURAL_POINTS | RRDR_OPTION_NOT_ALIGNED, 5);
        QUERY_WINDOW_CHECK(query_target_calculate_window(&qt), "valid natural-points window was rejected");
        QUERY_WINDOW_CHECK(qt.window.after == 1000000005 && qt.window.before == 1000000600,
                           "natural-points endpoints changed");
        QUERY_WINDOW_CHECK(qt.window.points == 10 && qt.window.group == 12 &&
                           qt.window.query_granularity == 5 && qt.window.resampling_group == 12,
                           "natural-points layout changed");
    }

    {
        QUERY_TARGET qt;
        query_window_test_target_init(
            &qt, -600, 0, 10, 0, RRDR_GROUPING_AVERAGE, RRDR_OPTION_NOT_ALIGNED, 1);
        QUERY_WINDOW_CHECK(query_target_calculate_window(&qt), "valid relative window was rejected");
        QUERY_WINDOW_CHECK(qt.window.relative, "relative window classification changed");
    }

    if(maximum > INT_MAX) {
        const time_t large_resampling = (time_t)((uint64_t)INT_MAX + 1);
        QUERY_TARGET qt;
        query_window_test_target_init(
            &qt, 1000000000, 1000000600, 2, large_resampling,
            RRDR_GROUPING_AVERAGE, RRDR_OPTION_NOT_ALIGNED, 1);
        QUERY_WINDOW_CHECK(query_target_calculate_window(&qt), "representable cadence above INT_MAX was rejected");
        QUERY_WINDOW_CHECK(qt.window.group == (size_t)large_resampling,
                           "cadence above INT_MAX was narrowed");
        QUERY_WINDOW_CHECK(qt.window.after == (time_t)(1000000600LL - 4294967295LL),
                           "large representable final window changed");

        time_t timestamps[2] = { 0 };
        RRDR r = {
            .n = 2,
            .t = timestamps,
            .internal = { .qt = &qt },
        };
        rrd2rrdr_set_timestamps(&r);
        QUERY_WINDOW_CHECK(r.view.update_every == large_resampling,
                           "RRDR cadence above INT_MAX was narrowed");
        QUERY_WINDOW_CHECK(timestamps[1] == qt.window.before,
                           "large representable timestamps did not end at before");

        if(sizeof(time_t) > sizeof(size_t)) {
            const time_t duration_above_size_max = (time_t)(((uint64_t)INT_MAX + 1) * 5);
            query_window_test_target_init(
                &qt, 1000000000, 1000000600, 2, duration_above_size_max,
                RRDR_GROUPING_AVERAGE,
                RRDR_OPTION_NATURAL_POINTS | RRDR_OPTION_NOT_ALIGNED, 5);
            QUERY_WINDOW_CHECK(query_target_calculate_window(&qt),
                               "representable time64 duration above SIZE_MAX was rejected");
            QUERY_WINDOW_CHECK(qt.window.group == (size_t)((uint64_t)INT_MAX + 1),
                               "time64 duration above SIZE_MAX changed its group");
        }
    }

    for(size_t i = 0; i < 2; i++) {
        QUERY_TARGET qt;
        query_window_test_target_init(
            &qt, 1000000000, 1000000600, 2, maximum, RRDR_GROUPING_AVERAGE,
            i ? RRDR_OPTION_NOT_ALIGNED : 0, 1);
        QUERY_WINDOW_CHECK(!query_target_calculate_window(&qt),
                           "unrepresentable maximum resampling window was accepted");
    }

    {
        RRDSET *st = rrdset_create_localhost(
            "netdata", "unittest-query-window-resampling", "unittest-query-window-resampling",
            "netdata", NULL, "Unit Testing", "x", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);
        rrddim_add(st, "d", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

        QUERY_TARGET_REQUEST request = {
            .version = 1,
            .st = st,
            .after = 1000000000,
            .before = 1000000600,
            .points = 2,
            .resampling_time = maximum,
            .alerts = "unittest-alert:*",
            .time_group_method = RRDR_GROUPING_AVERAGE,
            .options = RRDR_OPTION_NOT_ALIGNED,
            .query_source = QUERY_SOURCE_UNITTEST,
            .priority = STORAGE_PRIORITY_SYNCHRONOUS,
        };

        // the request's resampling time is clamped before the window is calculated
        QUERY_TARGET *qt = query_target_create(&request);
        QUERY_WINDOW_CHECK(qt && qt->request.resampling_time == API_QUERY_TIME_SPAN_MAX &&
                               qt->window.group >= (size_t)API_QUERY_TIME_SPAN_MAX,
                           "query target did not clamp the maximum resampling time");
        query_target_release(qt);

        // a window that cannot be represented is still rejected, and the pool recovers
        request.resampling_time = 60;
        request.after = nd_time_t_min();
        QUERY_WINDOW_CHECK(!query_target_create(&request),
                           "query target accepted an unrepresentable window");

        request.after = 1000000000;
        qt = query_target_create(&request);
        QUERY_WINDOW_CHECK(qt, "query target pool did not recover after rejected window");
        query_target_release(qt);
    }

#undef QUERY_WINDOW_CHECK

    return errors;
}

// ----------------------------------------------------------------------------
// extreme cardinality protection: a storage engine with only the retention of the metrics of the test

#define EC_TIERS 2
#define EC_INSTANCES 1102 // enough to exceed the default "extreme cardinality keep instances"
#define EC_KEEP 1000

static struct ec_metric {
    UUIDMAP_ID id;
    time_t last_time_s[EC_TIERS]; // 0 = no retention
} ec_metrics[EC_INSTANCES + 2];
static size_t ec_metrics_used = 0;

static struct ec_metric *ec_metric_find(UUIDMAP_ID id) {
    for(size_t i = 0; i < ec_metrics_used; i++)
        if(ec_metrics[i].id == id)
            return &ec_metrics[i];

    return NULL;
}

// the storage instance is the tier number, plus one
static bool ec_metric_retention_by_id(STORAGE_INSTANCE *si, UUIDMAP_ID id, time_t *first_entry_s, time_t *last_entry_s) {
    struct ec_metric *m = ec_metric_find(id);
    if(!m)
        return false;

    *last_entry_s = m->last_time_s[(uintptr_t)si - 1];
    *first_entry_s = *last_entry_s ? 1000 : 0;
    return true;
}

static void ec_metric_retention_delete_by_id(STORAGE_INSTANCE *si, UUIDMAP_ID id) {
    struct ec_metric *m = ec_metric_find(id);
    if(m)
        m->last_time_s[(uintptr_t)si - 1] = 0;
}

static struct ec_metric *ec_metric_add(RRDSET *st, const char *id, time_t tier0_last_s, time_t tier1_last_s) {
    RRDDIM *rd = rrddim_add(st, id, NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    struct ec_metric *m = &ec_metrics[ec_metrics_used++];
    *m = (struct ec_metric){ .id = rd->uuid, .last_time_s = { tier0_last_s, tier1_last_s } };
    return m;
}

// Metrics without any retention must not decide if their instance is cleared: an instance that still has tier 0
// retention was cleared again and again without any effect, and the retention scan never ended.
static int test_extreme_cardinality_ignores_metrics_without_retention(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    RRD_DB_MODE old_default_rrd_memory_mode = default_rrd_memory_mode;
    default_rrd_memory_mode = RRD_DB_MODE_ALLOC;

    int rc = 0;
#define EC_CHECK(cond, msg) do { if(!(cond)) { fprintf(stderr, "%s: %s\n", __FUNCTION__, msg); rc = 1; } } while(0)

    const char *context = "unittest.extreme_cardinality";
    struct ec_metric *with_tier0 = NULL, *without_tier0 = NULL;
    ec_metrics_used = 0;

    RRDSET **charts = callocz(EC_INSTANCES, sizeof(*charts));
    for(size_t i = 0; i < EC_INSTANCES; i++) {
        char id[64];
        snprintfz(id, sizeof(id), "unittest-extreme-cardinality-%zu", i);
        charts[i] = rrdset_create_localhost(
            "netdata", id, NULL, "netdata", context,
            "Unit Testing", "x", "unittest", NULL, 1, 1, RRDSET_TYPE_LINE);

        // the first two, which are examined first, have also a metric without any retention
        struct ec_metric *m = ec_metric_add(charts[i], "stored", i == 0 ? 2000 : 0, 2000);
        if(i < 2)
            ec_metric_add(charts[i], "empty", 0, 0);

        if(i == 0) with_tier0 = m;
        if(i == 1) without_tier0 = m;
    }

    // archive them
    for(size_t i = 0; i < EC_INSTANCES; i++)
        rrdset_free(charts[i]);
    freez(charts);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);

    size_t old_storage_tiers = nd_profile.storage_tiers;
    typeof(localhost->db[0]) old_db[EC_TIERS];
    STORAGE_ENGINE eng = *localhost->db[0].eng;
    eng.api.metric_retention_by_id = ec_metric_retention_by_id;
    eng.api.metric_retention_delete_by_id = ec_metric_retention_delete_by_id;
    for(size_t tier = 0; tier < EC_TIERS; tier++) {
        old_db[tier] = localhost->db[tier];
        localhost->db[tier].eng = &eng;
        localhost->db[tier].si = (STORAGE_INSTANCE *)(uintptr_t)(tier + 1);
    }
    nd_profile.storage_tiers = EC_TIERS;
    rrdcontext_count_db_rotation(); // the protection waits for the first rotation

    RRDCONTEXT_ACQUIRED *rca =
        (RRDCONTEXT_ACQUIRED *)dictionary_get_and_acquire_item(localhost->rrdctx.contexts, context);
    RRDCONTEXT *rc_ctx = rrdcontext_acquired_value(rca);

    // what rrdcontext_recalculate_context_retention() does, but not forever
    size_t passes = 0;
    while(rrdcontext_post_process_updates(rc_ctx, true, RRD_FLAG_UPDATE_REASON_DB_ROTATION, false) && ++passes < 10) ;

    size_t kept = 0;
    for(size_t i = 0; i < ec_metrics_used; i++)
        if(!ec_metrics[i].last_time_s[0] && ec_metrics[i].last_time_s[1])
            kept++;

    EC_CHECK(passes == 1, "the instances were not cleared in exactly one pass");
    EC_CHECK(with_tier0->last_time_s[0] && with_tier0->last_time_s[1], "a metric with tier 0 retention was cleared");
    EC_CHECK(!without_tier0->last_time_s[1], "an instance without tier 0 retention was not eligible");
    EC_CHECK(kept == EC_KEEP, "the number of instances kept without tier 0 retention is wrong");
#undef EC_CHECK

    // nothing has retention any more: remove the instances and their metrics
    ec_metrics_used = 0;
    rrdcontext_post_process_updates(rc_ctx, true, RRD_FLAG_UPDATE_REASON_DB_ROTATION, false);
    rrdcontext_release(rca);

    for(size_t tier = 0; tier < EC_TIERS; tier++)
        localhost->db[tier] = old_db[tier];
    nd_profile.storage_tiers = old_storage_tiers;

    rrdcontext_garbage_collect_single_host(localhost, false);

    default_rrd_memory_mode = old_default_rrd_memory_mode;
    return rc;
}

int run_all_mockup_tests(void)
{
    fprintf(stderr, "%s() running...\n", __FUNCTION__ );
    if(check_strdupz_path_subpath())
        return 1;

    if(check_number_printing())
        return 1;

    if(test_jsonwrap_v2_partial_data_trimming_raw_metadata())
        return 1;

    if(check_rrdcalc_comparisons())
        return 1;

#if defined(OS_LINUX)
    if(proc_net_protocols_unittest() || proc_net_protocols_function_unittest())
        return 1;

    if(proc_interrupts_unittest())
        return 1;
#endif
    if(test_incremental_sum_lookup_respects_update_every())
        return 1;

    if(test_ram_engine_gap_fills_only_missed_intervals())
        return 1;

    if(test_rrdmetric_algorithm_follows_rrddim())
        return 1;

    if(test_rrddim_add_does_not_bump_metadata_version())
        return 1;

    if(test_rrddim_scale_minimum_magnitude())
        return 1;

    if(test_rrddim_collected_minimum_magnitude())
        return 1;

    if(test_rrdset_homogeneity_multiplier_sign())
        return 1;

    if(test_rrddim_divisor_normalization())
        return 1;

    if(test_rrdset_rejects_invalid_update_every())
        return 1;

    if(test_rrdset_free_does_not_collect_name_index_per_chart())
        return 1;

    if(test_rrdset_recreated_chart_keeps_its_instance())
        return 1;

    if(test_rrdset_recreated_dimension_keeps_its_metric())
        return 1;

    if(test_rrdset_context_switch_releases_old_instance())
        return 1;

    if(test_rrdset_blank_context_is_not_used())
        return 1;

    if(test_extreme_cardinality_ignores_metrics_without_retention())
        return 1;

    if(metadata_final_flush_unittest())
        return 1;

    if(test_health_acquire_keeps_obsolete_chart_unaccessed())
        return 1;

    if(test_rrdinstance_rrdset_cached_follows_the_instance())
        return 1;

    if(test_query_target_looks_each_chart_up_once())
        return 1;
    if(test_query_target_pins_its_hosts())
        return 1;

    // These cover one invariant between them, so run them all and report every failure rather than
    // short-circuiting on the first - a partial result here is hard to read. Deliberately no count
    // in this comment: it went stale the first time a test was added.
    int receiver_replication_failures = 0;
    receiver_replication_failures += test_receiver_replication_released_on_chart_teardown();
    receiver_replication_failures += test_receiver_replication_counter_does_not_wrap();
    receiver_replication_failures += test_receiver_replication_release_does_not_steal();
    receiver_replication_failures += test_receiver_replication_completion_ratio();
    receiver_replication_failures += test_receiver_replication_duplicate_claim_does_not_change_accounting();
    receiver_replication_failures += test_receiver_replication_obsolete_keeps_claim();
    receiver_replication_failures += test_receiver_replication_ownership_under_concurrency();
    if(receiver_replication_failures)
        return 1;

    if(test_rrdr_relative_window_extreme_values())
        return 1;

    if(test_inicfg_double_values())
        return 1;

    if(test_inicfg_section_reload())
        return 1;

    if(test_query_window_resampling_boundaries())
        return 1;

    if(test_query_memory_estimate())
        return 1;

    if(test_query_memory_reservations_balance())
        return 1;

    if(test_variable_renames())
        return 1;

    if(run_test(&test1))
        return 1;

    if(run_test(&test2))
        return 1;

    if(run_test(&test3))
        return 1;

    if(run_test(&test4))
        return 1;

    if(run_test(&test5))
        return 1;

    if(run_test(&test5b))
        return 1;

    if(run_test(&test6))
        return 1;

    if(run_test(&test7))
        return 1;

    if(run_test(&test8))
        return 1;

    if(run_test(&test9))
        return 1;

    if(run_test(&test10))
        return 1;

    if(run_test(&test11))
        return 1;

    if(run_test(&test12))
        return 1;

    if(run_test(&test13))
        return 1;

    if(run_test(&test14))
        return 1;

    if(run_test(&test14b))
        return 1;

    if(run_test(&test14c))
        return 1;

    if(run_test(&test15))
        return 1;



    return 0;
}

int test_sqlite(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__ );
    sqlite3  *db_mt;
    fprintf(stderr, "Testing SQLIte\n");

    int rc = sqlite3_open(":memory:", &db_mt);
    if (rc != SQLITE_OK) {
        fprintf(stderr,"Failed to test SQLite: DB init failed\n");
        return 1;
    }

    rc = sqlite3_exec_monitored(db_mt, "CREATE TABLE IF NOT EXISTS mine (id1, id2);", 0, 0, NULL);
    if (rc != SQLITE_OK) {
        fprintf(stderr,"Failed to test SQLite: Create table failed\n");
        return 1;
    }

    rc = sqlite3_create_function(db_mt, "now_usec", 1, SQLITE_ANY, 0, sqlite_now_usec, 0, 0);
    if (unlikely(rc != SQLITE_OK)) {
        fprintf(stderr, "Failed to register internal now_usec function");
        return 1;
    }

    // an UPDATE of the empty table would succeed without ever calling the function
    sqlite3_stmt *res = NULL;
    rc = sqlite3_prepare_v2(db_mt, "SELECT now_usec(0);", -1, &res, 0);
    if (rc != SQLITE_OK) {
        fprintf(stderr,"Failed to test SQLite: prepare of now_usec() failed\n");
        return 1;
    }
    // realtime is not monotonic: a clock step during an attempt can put a correct value outside
    // [before, after], so retry; a wrong clock or unit misses on every attempt
    bool in_bounds = false;
    usec_t before = 0, after = 0;
    int64_t usec = 0;
    for (int attempt = 0; attempt < 3 && !in_bounds; attempt++) {
        if (attempt && sqlite3_reset(res) != SQLITE_OK) {
            fprintf(stderr,"Failed to test SQLite: reset of now_usec() failed\n");
            sqlite3_finalize(res);
            return 1;
        }
        before = now_realtime_usec();
        rc = sqlite3_step(res);
        after = now_realtime_usec();
        if (rc != SQLITE_ROW || sqlite3_column_type(res, 0) != SQLITE_INTEGER) {
            fprintf(stderr,"Failed to test SQLite: now_usec() returned rc %d, not an integer row\n", rc);
            sqlite3_finalize(res);
            return 1;
        }
        usec = sqlite3_column_int64(res, 0);
        in_bounds = (before <= after && (int64_t)before <= usec && usec <= (int64_t)after);
    }
    sqlite3_finalize(res);
    if (!in_bounds) {
        fprintf(stderr,"Failed to test SQLite: now_usec() returned %" PRId64 ", outside [%" PRIu64 ", %" PRIu64 "]\n",
                usec, (uint64_t)before, (uint64_t)after);
        return 1;
    }

    fprintf(stderr,"SQLite is OK\n");
    (void) sqlite3_close_v2(db_mt);

    // summed, not short-circuited, so each failing suite reports
    int dqs_errors = sql_migration_dqs_unittest();
    dqs_errors += ctx_dimension_list_dqs_unittest();
    if (dqs_errors)
        return 1;

    return sqlite_lease_unittest();
}

#ifdef OS_WINDOWS
int unit_test_windows_os_version(void) {
    static const struct {
        const char *product_name;
        const char *display_version;
        const char *edition_id;
        DWORD build;
        DWORD ubr;
        bool has_ubr;
        bool is_server;
        const char *name;
        const char *version;
        const char *release;
        const char *edition;
        const char *exact_build;
    } cases[] = {
        {"Windows Server 2022 Datacenter", "21H2", "ServerDatacenter", 20348, 2582, true, true,
         "Windows Server", "2022", "21H2", "Datacenter", "20348.2582"},
        {"Windows 10 Home", "24H2", "Core", 26100, 2605, true, false,
         "Windows", "11", "24H2", "Home", "26100.2605"},
        {"Windows 10 Home", "22H2", "Core", 19045, 0, true, false,
         "Windows", "10", "22H2", "Home", "19045.0"},
        {"Microsoft Windows Server 2022 Datacenter: Azure Edition", "23H2", "ServerDatacenter", 20348, 0, true, true,
         "Windows Server", "2022", "23H2", "Datacenter: Azure Edition", "20348.0"},
        {NULL, NULL, "Professional", 26100, 0, false, false,
         "Windows", "11", "", "Professional", ""},
        {NULL, NULL, "ServerDatacenter", 25000, 0, false, true,
         "Windows Server", "2022", "", "ServerDatacenter", ""},
        {NULL, NULL, "ServerDatacenter", 26100, 0, false, true,
         "Windows Server", "2025", "", "ServerDatacenter", ""},
    };

    int failures = 0;
    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        NETDATA_WINDOWS_OS_LABELS labels;
        netdata_windows_parse_os_labels(&labels, cases[i].product_name, cases[i].display_version, cases[i].edition_id,
                                        cases[i].build, cases[i].ubr, cases[i].has_ubr, cases[i].is_server);
        if(strcmp(labels.name, cases[i].name) || strcmp(labels.version, cases[i].version) ||
           strcmp(labels.release, cases[i].release) || strcmp(labels.edition, cases[i].edition) ||
           strcmp(labels.build, cases[i].exact_build)) {
            fprintf(stderr,
                    "unit_test_windows_os_version: case '%s' produced name='%s' version='%s' release='%s' edition='%s' build='%s'\n",
                    cases[i].product_name ? cases[i].product_name : "(NULL)",
                    labels.name, labels.version, labels.release, labels.edition, labels.build);
            failures++;
        }
    }

    static const struct {
        const char *product_name;
        DWORD build;
        bool is_server;
        const char *expected;
    } version_cases[] = {
        {"Windows 10 Home", 19045, false, "Microsoft Windows 10 Home"},
        {"Windows 10 Home", 26100, false, "Microsoft Windows 11 Home"},
        {"Windows Server 2022 Datacenter", 20348, true, "Microsoft Windows Server 2022 Datacenter"},
    };

    for (size_t i = 0; i < sizeof(version_cases) / sizeof(version_cases[0]); i++) {
        char version[256];
        netdata_windows_format_os_version(version, sizeof(version), version_cases[i].product_name,
                                          version_cases[i].build, version_cases[i].is_server);
        if (strcmp(version, version_cases[i].expected)) {
            fprintf(stderr, "unit_test_windows_os_version: formatter case '%s' produced '%s'\n",
                    version_cases[i].product_name, version);
            failures++;
        }
    }

    static const struct {
        DWORD build;
        bool is_server;
        const char *edition_id;
        const char *expected;
    } id_like_cases[] = {
        {25000, true, "ServerDatacenter", "Windows-Server-2022-ServerDatacenter"},
        {26100, true, "ServerDatacenter", "Windows-Server-2025-ServerDatacenter"},
        {9600, true, "ServerDatacenter", "Windows-Server-2012R2-ServerDatacenter"},
        {26100, false, "Core", "Windows-11-Core"},
        {19045, false, NULL, "Windows-10"},
    };

    for (size_t i = 0; i < sizeof(id_like_cases) / sizeof(id_like_cases[0]); i++) {
        char id_like[256];
        netdata_windows_format_os_id_like(id_like, sizeof(id_like), id_like_cases[i].build,
                                          id_like_cases[i].edition_id, id_like_cases[i].is_server);
        if (strcmp(id_like, id_like_cases[i].expected)) {
            fprintf(stderr, "unit_test_windows_os_version: id-like build %u produced '%s'\n",
                    id_like_cases[i].build, id_like);
            failures++;
        }
    }

    if(failures) {
        fprintf(stderr, "unit_test_windows_os_version: %d failure(s)\n", failures);
        return 1;
    }

    fprintf(stderr, "unit_test_windows_os_version: OK (%zu label, %zu formatter, %zu id-like cases)\n",
            sizeof(cases) / sizeof(cases[0]), sizeof(version_cases) / sizeof(version_cases[0]),
            sizeof(id_like_cases) / sizeof(id_like_cases[0]));
    return 0;
}

int unit_test_windows_virt_normalize(void) {
    static const struct {
        const char *raw;
        const char *expected;
    } cases[] = {
        {"VMware Virtual Platform",            "vmware"},
        {"VMware7,1",                          "vmware"},
        {"VirtualBox",                         "oracle"},
        {"innotek GmbH VirtualBox",            "oracle"},
        {"Oracle Corporation VirtualBox",      "oracle"},
        {"Parallels Software International",   "parallels"},
        {"QEMU",                               "qemu"},
        {"QEMU Standard PC (i440FX + PIIX, 1995)", "qemu"},
        {"KVM",                                "kvm"},
        {"Standard PC (i440FX + PIIX, 1995)",  "unknown"},
        {"HVM domU",                           "xen"},
        {"Amazon EC2",                         "amazon"},
        {"amazon ec2",                         "amazon"},
        {"DigitalOcean Droplet",               "digitalocean"},
        {"Microsoft Hv",                       "microsoft"},
        {"Virtual Machine",                    "microsoft"},
        {"Hyper-V",                            "microsoft"},
        {"Microsoft Corporation",              "unknown"},
        {"Surface Laptop 5",                   "unknown"},
        {"HP ProLiant DL380 Gen10",            "unknown"},
        {"Linode",                             "unknown"},
        {"OpenStack",                          "unknown"},
        {"",                                   "none"},
        {NULL,                                 "none"},
    };

    int failures = 0;
    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        const char *got = netdata_windows_normalize_virt_string(cases[i].raw);
        if(strcmp(got, cases[i].expected) != 0) {
            fprintf(stderr,
                    "unit_test_windows_virt_normalize: case '%s' expected '%s' got '%s'\n",
                    cases[i].raw ? cases[i].raw : "(NULL)",
                    cases[i].expected,
                    got);
            failures++;
        }
    }

    if(failures) {
        fprintf(stderr, "unit_test_windows_virt_normalize: %d failure(s)\n", failures);
        return 1;
    }

    fprintf(stderr, "unit_test_windows_virt_normalize: OK (%zu cases)\n",
            sizeof(cases) / sizeof(cases[0]));
    return 0;
}

int unit_test_windows_virt_resolution(void) {
    static const struct {
        const char *wmi;
        const char *smbios;
        const char *registry;
        const char *expected;
    } cases[] = {
        {"vmware", "unknown", "oracle", "vmware"},
        {NULL, "unknown", "vmware", "vmware"},
        {NULL, "unknown", "oracle", "oracle"},
        {NULL, "unknown", NULL, "unknown"},
        {NULL, "kvm", "vmware", "kvm"},
        {NULL, NULL, "parallels", "parallels"},
        {NULL, NULL, NULL, "none"},
    };

    int failures = 0;
    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        const char *got = netdata_windows_resolve_virt_detection(
            cases[i].wmi, cases[i].smbios, cases[i].registry);
        if(strcmp(got, cases[i].expected) != 0) {
            fprintf(stderr,
                    "unit_test_windows_virt_resolution: case %zu expected '%s' got '%s'\n",
                    i,
                    cases[i].expected,
                    got);
            failures++;
        }
    }

    if(failures) {
        fprintf(stderr, "unit_test_windows_virt_resolution: %d failure(s)\n", failures);
        return 1;
    }

    fprintf(stderr, "unit_test_windows_virt_resolution: OK (%zu cases)\n",
            sizeof(cases) / sizeof(cases[0]));
    return 0;
}

int unit_test_windows_container(void) {
    int failures = 0;

    // Kubernetes env-var probe. NULL expected means "not detected via env, fall back to WMI".
    static const struct {
        const char *host;
        const char *port;
        const char *expected;
    } env_cases[] = {
        {"10.0.0.1", "443",  NETDATA_WIN_CONTAINER_KUBERNETES},
        {"10.0.0.1", "6443", NETDATA_WIN_CONTAINER_KUBERNETES},
        {"10.0.0.1", "",     NULL},
        {"",         "443",  NULL},
        {"",         "",     NULL},
        {NULL,       "443",  NULL},
        {"10.0.0.1", NULL,   NULL},
        {NULL,       NULL,   NULL},
    };

    for(size_t i = 0; i < sizeof(env_cases) / sizeof(env_cases[0]); i++) {
        const char *got = netdata_windows_container_from_env(env_cases[i].host, env_cases[i].port);
        bool ok = (got == NULL && env_cases[i].expected == NULL) ||
                  (got != NULL && env_cases[i].expected != NULL && strcmp(got, env_cases[i].expected) == 0);
        if(!ok) {
            fprintf(stderr,
                    "unit_test_windows_container: env case %zu (host='%s' port='%s') expected '%s' got '%s'\n",
                    i,
                    env_cases[i].host ? env_cases[i].host : "(NULL)",
                    env_cases[i].port ? env_cases[i].port : "(NULL)",
                    env_cases[i].expected ? env_cases[i].expected : "(NULL)",
                    got ? got : "(NULL)");
            failures++;
        }
    }

    // Container classification -> detection-method mapping.
    static const struct {
        const char *container;
        const char *expected;
    } map_cases[] = {
        {NETDATA_WIN_CONTAINER_KUBERNETES, NETDATA_WIN_CONTAINER_KUBERNETES_DETECT},
        {NETDATA_WIN_CONTAINER_WINDOWS,    NETDATA_WIN_CONTAINER_WINDOWS_DETECT},
        {NETDATA_WIN_CONTAINER_NONE,       NETDATA_WIN_CONTAINER_NONE},
        {"unexpected-value",               NETDATA_WIN_CONTAINER_NONE},
        {NULL,                             NETDATA_WIN_CONTAINER_NONE},
    };

    for(size_t i = 0; i < sizeof(map_cases) / sizeof(map_cases[0]); i++) {
        const char *got = netdata_windows_container_detection_method(map_cases[i].container);
        if(strcmp(got, map_cases[i].expected) != 0) {
            fprintf(stderr,
                    "unit_test_windows_container: map case '%s' expected '%s' got '%s'\n",
                    map_cases[i].container ? map_cases[i].container : "(NULL)",
                    map_cases[i].expected,
                    got);
            failures++;
        }
    }

    if(failures) {
        fprintf(stderr, "unit_test_windows_container: %d failure(s)\n", failures);
        return 1;
    }

    fprintf(stderr, "unit_test_windows_container: OK (%zu env + %zu map cases)\n",
            sizeof(env_cases) / sizeof(env_cases[0]),
            sizeof(map_cases) / sizeof(map_cases[0]));
    return 0;
}
#endif
