// SPDX-License-Identifier: GPL-3.0-or-later

#include "api_v2_calls.h"

int api_v2_progress(RRDHOST *host __maybe_unused, struct web_client *w, char *url) {
    char *transaction = NULL;

    char *name, *value;
    while(web_api_query_next_param(&url, &name, &value)) {
        if(!strcmp(name, "transaction")) transaction = value;
    }

    nd_uuid_t tr = {0};
    uuid_parse_flexi(transaction, tr);

    nrpc_call_request_progress(&tr);

    return web_api_v2_report_progress(&tr, w->response.data);
}
