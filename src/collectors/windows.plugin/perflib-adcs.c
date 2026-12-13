// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// Per certificate template (instance) charts, in collection order.
static const struct perflib_chart adcs_charts[] = {
    {.id = "requests",
     .family = "requests",
     .context = "adcs.cert_requests",
     .title = "Certificate requests processed",
     .units = "requests/s",
     .priority = PRIO_ADCS_CERT_REQUESTS_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Requests/sec", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "request_processing_time",
     .family = "requests",
     .context = "adcs.cert_request_processing_time",
     .title = "Certificate last request processing time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_REQUESTS_PROCESSING_TIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Request processing time (ms)", "processing_time", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "retrievals",
     .family = "retrievals",
     .context = "adcs.cert_retrievals",
     .title = "Total of certificate retrievals",
     .units = "retrievals/s",
     .priority = PRIO_ADCS_CERT_RETRIVALS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Retrievals/sec", "retrievals", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "failed_requests",
     .family = "requests",
     .context = "adcs.cert_failed_requests",
     .title = "Certificate failed requests processed",
     .units = "requests/s",
     .priority = PRIO_ADCS_CERT_FAILED_REQUESTS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Failed Requests/sec", "failed", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "issued_requests",
     .family = "requests",
     .context = "adcs.cert_issued_requests",
     .title = "Certificate issued requests processed",
     .units = "requests/s",
     .priority = PRIO_ADCS_CERT_ISSUED_REQUESTS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Issued Requests/sec", "issued", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "pending_requests",
     .family = "requests",
     .context = "adcs.cert_pending_requests",
     .title = "Certificate pending requests processed",
     .units = "requests/s",
     .priority = PRIO_ADCS_CERT_PENDING_REQUESTS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Pending Requests/sec", "pending", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "challenge_responses",
     .family = "responses",
     .context = "adcs.cert_challenge_responses",
     .title = "Certificate challenge responses",
     .units = "responses/s",
     .priority = PRIO_ADCS_CERT_CHALLENGE_RESPONSES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Challenge Responses/sec", "challenge", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "retrievals_processing_time",
     .family = "retrievals",
     .context = "adcs.cert_retrieval_processing_time",
     .title = "Certificate last retrieval processing time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_RETRIEVAL_PROCESSING_TIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Retrieval processing time (ms)", "processing_time", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "request_cryptographic_signing_time",
     .family = "timings",
     .context = "adcs.cert_request_cryptographic_signing_time",
     .title = "Certificate last signing operation request time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_REQ_CRYPTO_SIGNING_TIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Request cryptographic signing time (ms)", "signing_time", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "request_policy_module_processing_time",
     .family = "timings",
     .context = "adcs.cert_request_policy_module_processing",
     .title = "Certificate last policy module processing request time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_REQ_POLICY_MODULE_PROCESS_TIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Request policy module processing time (ms)", "processing_time", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "challenge_response_processing_time",
     .family = "timings",
     .context = "adcs.cert_challenge_response_processing_time",
     .title = "Certificate last challenge response time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_CHALLENGE_RESP_PROCESSING_TIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Challenge Response processing time (ms)", "processing_time", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "signed_certificate_timestamp_lists",
     .family = "timings",
     .context = "adcs.cert_signed_certificate_timestamp_lists",
     .title = "Certificate Signed Certificate Timestamp Lists processed",
     .units = "lists/s",
     .priority = PRIO_ADCS_CERT_SIGNED_CERTIFICATE_TIMESTAMP_LIST,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Signed Certificate Timestamp Lists/sec", "signed_timestamp_list", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "signed_certificate_timestamp_list_processing_time",
     .family = "timings",
     .context = "adcs.cert_signed_certificate_timestamp_list_processing_time",
     .title = "Certificate last Signed Certificate Timestamp List process time",
     .units = "seconds",
     .priority = PRIO_ADCS_CERT_SIGNED_CERTIFICATE_TIMESTAMP_PROC_TIME_LIST,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(PERFLIB_DIM("Signed Certificate Timestamp List processing time (ms)", "list", 1, 1000, RRD_ALGORITHM_ABSOLUTE))},
};

static const struct perflib_instance_chart_set adcs_chart_set = PERFLIB_INSTANCE_CHART_SET(
    adcs_charts,
    .type = "adcs",
    .module = "PerflibADCS",
    .id_prefix = "cert_",
    .label_key = "cert");

struct adcs_certificate {
    struct perflib_instance_charts charts;
};

static DICTIONARY *adcs_certificates = NULL;

static void initialize(void)
{
    adcs_certificates = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct adcs_certificate));
}

#define CERTIFICATION_AUTHORITY "Certification Authority"
static bool do_ADCS(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, CERTIFICATION_AUTHORITY);
    if (!pObjectType)
        return false;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        struct adcs_certificate *ptr = dictionary_set(adcs_certificates, windows_shared_buffer, NULL, sizeof(*ptr));

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = ptr};
        perflib_instance_charts_collect(
            &adcs_chart_set, &ptr->charts, windows_shared_buffer, windows_shared_buffer, &inst, update_every);
    }

    return true;
}

int do_PerflibADCS(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    DWORD id = RegistryFindIDByName(CERTIFICATION_AUTHORITY);
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    if (!do_ADCS(pDataBlock, update_every))
        return 0;

    return 0;
}
