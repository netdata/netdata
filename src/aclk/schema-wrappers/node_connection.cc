// SPDX-License-Identifier: GPL-3.0-or-later

#include "nodeinstance/connection/v1/connection.pb.h"
#include "node_connection.h"

#include "schema_wrapper_utils.h"

#include <sys/time.h>
#include <stdlib.h>

char *generate_node_instance_connection(size_t *len, const node_instance_connection_t *data) {
    nodeinstance::v1::UpdateNodeInstanceConnection msg;

    if(data->claim_id)
        msg.set_claim_id(data->claim_id);
    msg.set_node_id(data->node_id);

    msg.set_liveness(data->live);
    msg.set_queryable(data->queryable);

    msg.set_session_id(data->session_id);
    msg.set_hops(data->hops);

    struct timeval tv;
    gettimeofday(&tv, NULL);

    set_google_timestamp_from_timeval(tv, msg.mutable_updated_at());

    capabilities_set(msg.mutable_capabilities(), data->capabilities);

    return proto_message_to_bin(msg, len);
}
