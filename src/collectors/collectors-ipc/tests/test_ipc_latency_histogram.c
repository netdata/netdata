// SPDX-License-Identifier: GPL-3.0-or-later

#include "collectors/collectors-ipc/ipc-latency-histogram.h"

static int expect_bucket(usec_t duration_ut, size_t expected)
{
    size_t bucket = ipc_latency_histogram_bucket(duration_ut);
    if (bucket == expected)
        return 0;

    fprintf(stderr, "FAIL: %llu us -> %s, expected %s\n",
            (unsigned long long)duration_ut, ipc_latency_histogram_dims[bucket], ipc_latency_histogram_dims[expected]);
    return 1;
}

static int test_bucket_boundaries(void)
{
    // le_Xms means duration <= X ms, compared in microseconds
    static const struct {
        usec_t duration_ut;
        size_t bucket;
    } cases[] = {
        { 0, 0 },          { 1000, 0 },       { 1001, 1 },       { 1999, 1 },
        { 5000, 1 },       { 5001, 2 },       { 5999, 2 },       { 10000, 2 },
        { 10001, 3 },      { 50000, 3 },      { 50001, 4 },      { 100000, 4 },
        { 100001, 5 },     { 500000, 5 },     { 500001, 6 },     { 1000000, 6 },
        { 1000001, 7 },    { 1999999, 7 },    { 60000000, 7 },
    };

    int failed = 0;
    for (size_t i = 0; i < _countof(cases); i++)
        failed |= expect_bucket(cases[i].duration_ut, cases[i].bucket);
    return failed;
}

// The plugins.d text the external plugins emitted before the helper existed.
static const char expected_output[] =
    "CHART netdata.test_duration '' 'Test Request Duration' 'requests/s' test.plugin netdata.test.request_duration_ms stacked 140023 2\n"
    "DIMENSION le_1ms '' incremental 1 1\n"
    "DIMENSION le_5ms '' incremental 1 1\n"
    "DIMENSION le_10ms '' incremental 1 1\n"
    "DIMENSION le_50ms '' incremental 1 1\n"
    "DIMENSION le_100ms '' incremental 1 1\n"
    "DIMENSION le_500ms '' incremental 1 1\n"
    "DIMENSION le_1000ms '' incremental 1 1\n"
    "DIMENSION gt_1000ms '' incremental 1 1\n"
    "BEGIN netdata.test_duration 1000000\n"
    "SET le_1ms = 2\n"
    "SET le_5ms = 1\n"
    "SET le_10ms = 0\n"
    "SET le_50ms = 0\n"
    "SET le_100ms = 0\n"
    "SET le_500ms = 0\n"
    "SET le_1000ms = 1\n"
    "SET gt_1000ms = 1\n"
    "END\n";

static int test_emitter_output(void)
{
    IPC_LATENCY_HISTOGRAM h = { 0 };
    ipc_latency_histogram_observe(&h, 10);
    ipc_latency_histogram_observe(&h, 1000);
    ipc_latency_histogram_observe(&h, 1500);
    ipc_latency_histogram_observe(&h, 999999);
    ipc_latency_histogram_observe(&h, 5000000);

    // capture stdout in a pipe: the output is far smaller than the pipe buffer
    int fds[2];
    if (pipe(fds) == -1) {
        perror("pipe");
        return 1;
    }

    fflush(stdout);
    int saved_stdout = dup(STDOUT_FILENO);
    if (saved_stdout == -1 || dup2(fds[1], STDOUT_FILENO) == -1) {
        perror("redirect stdout");
        return 1;
    }

    ipc_latency_histogram_chart_definition(
        "netdata.test_duration", "Test Request Duration", "requests/s", "test.plugin",
        "netdata.test.request_duration_ms", 140023, 2);
    ipc_latency_histogram_chart_values("netdata.test_duration", USEC_PER_SEC, &h);

    fflush(stdout);
    if (dup2(saved_stdout, STDOUT_FILENO) == -1) {
        perror("restore stdout");
        return 1;
    }
    close(saved_stdout);
    close(fds[1]);

    char actual[sizeof(expected_output) * 2] = { 0 };
    ssize_t n = 0, r;
    while (n < (ssize_t)sizeof(actual) - 1 && (r = read(fds[0], actual + n, sizeof(actual) - 1 - (size_t)n)) > 0)
        n += r;
    close(fds[0]);

    if (n == (ssize_t)(sizeof(expected_output) - 1) && memcmp(actual, expected_output, (size_t)n) == 0)
        return 0;

    fprintf(stderr, "FAIL: emitter output differs\n--- expected\n%s--- actual\n%s", expected_output, actual);
    return 1;
}

int main(void)
{
    int failed = 0;
    failed |= test_bucket_boundaries();
    failed |= test_emitter_output();

    if (failed)
        return 1;

    printf("ipc-latency-histogram: all tests passed\n");
    return 0;
}
