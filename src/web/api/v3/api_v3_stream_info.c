// SPDX-License-Identifier: GPL-3.0-or-later

#include "api_v3_calls.h"

int api_v3_stream_info(RRDHOST *host __maybe_unused, struct web_client *w, char *url __maybe_unused) {
    const char *machine_guid = NULL;

    char *name, *value;
    while(web_api_query_next_param(&url, &name, &value)) {
        if(!strcmp(name, "machine_guid"))
            machine_guid = value;
    }

    return stream_info_to_json_v1(w->response.data, machine_guid);
}
