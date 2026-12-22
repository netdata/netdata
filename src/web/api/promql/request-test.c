// SPDX-License-Identifier: GPL-3.0-or-later

#include "request.h"

typedef struct {
    const char *name, *target, *payload, *content_type, *query, *message;
    size_t query_length, matchers;
    bool post;
} REQUEST_CASE;

int promql_request_fixture(netdata_promql_engine_t *engine) {
    static const REQUEST_CASE tests[] = {
        {"body-first", "/api/v1/series?query=url&match[]=u", "query=body&match[]=a&match[]=b",
         "application/x-www-form-urlencoded", "body", NULL, 4, 3, true},
        {"escaped-separators", "/api/v1/query?query=a%26b%3Dc+%2B", NULL, NULL, "a&b=c +", NULL, 7, 0, false},
        {"embedded-nul", "/api/v1/query?query=a%00b", NULL, NULL, "a\0b", NULL, 3, 0, false},
        {"empty-first", "/api/v1/query?query=&query=next", NULL, NULL, "", NULL, 0, 0, false},
        {"invalid-field", "/api/v1/query?query=%QQ&query=ok", NULL, NULL, "ok", "invalid URL escape ", 2, 0, false},
        {"semicolon-order", "/api/v1/query?query=%QQ&unused=x;y&query=ok", NULL, NULL,
         "ok", "invalid semicolon separator in query", 2, 0, false},
        {"escaped-semicolon", "/api/v1/query?%71uery=a%3Bb", NULL, NULL, "a;b", NULL, 3, 0, false},
        {"non-form-body", "/api/v1/query?query=url", "query=body", "application/json", "url", NULL, 3, 0, true},
        {"mime-error-first", "/api/v1/series?match[]=m", "unused=x;y&query=body",
         "application/x-www-form-urlencoded; broken", "body", "mime: invalid media parameter", 4, 1, true},
        {"mime-duplicate-same", "/api/v1/query?query=url", "query=body",
         "application/x-www-form-urlencoded; X=ok; x=\"ok\"", "body", NULL, 4, 0, true},
        {"mime-duplicate-different", "/api/v1/query?query=url", "query=body",
         "application/x-www-form-urlencoded; X=a; x=b", "url", "mime: duplicate parameter name", 3, 0, true},
        {"body-error-before-url", "/api/v1/query?query=%QQ", "query=%XX&query=body",
         "application/x-www-form-urlencoded", "body", "invalid URL escape ", 4, 0, true},
        {"mime-unicode-i", "/api/v1/query?query=url", "query=body",
         "APPL\xc4\xb0" "CATION/X-WWW-FORM-URLENCODED", "body", NULL, 4, 0, true},
        {"mime-unicode-k", "/api/v1/series?match[]=m", "query=body",
         "\xe2\x84\xaa", "", NULL, 0, 1, true},
    };
    // An absent limit parses as zero.
    netdata_promql_report_t *report = NULL;
    int64_t limit = -1;
    int errors = netdata_promql_api_parse_limit(engine, (netdata_promql_bytes_t){0}, NULL, &limit, &report) != NETDATA_PROMQL_OK;
    errors += limit != 0 || !report;
    if(report) netdata_promql_report_release(report);
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        const REQUEST_CASE *test = &tests[i];
        PROMQL_READ_FRAME frame = {0};
        int error = 0;
        PROMQL_FORM *form = promql_form_create(promql_bytes(test->target), promql_bytes(test->payload),
            test->content_type, test->post, &frame, &error);
        int failed = !form || error;
        if(form) {
            netdata_promql_bytes_t query = promql_form_value(form, PROMQL_PARAM_QUERY);
            failed += query.len != test->query_length ||
                (query.len == test->query_length && query.len && memcmp(query.data, test->query, (size_t)query.len));
            failed += promql_form_count(form, PROMQL_PARAM_MATCH) != test->matchers;
            failed += test->message ? !form->error.message || strcmp(form->error.message, test->message) : form->error.message != NULL;
            if(failed) fprintf(stderr, "request fixture %s: error %s\n", test->name, form->error.message ? form->error.message : "none");
        }
        promql_form_destroy(form);
        printf("{\"request_case\":\"%s\",\"errors\":%d}\n", test->name, failed);
        errors += failed;
    }
    return errors;
}
