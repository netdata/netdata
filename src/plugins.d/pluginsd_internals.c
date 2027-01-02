// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"

ssize_t send_to_plugin(const char *txt, PARSER *parser, STREAM_TRAFFIC_TYPE type) {
    if(!txt || !*txt || !parser)
        return 0;

    if(parser->send_to_plugin_cb)
        return parser->send_to_plugin_cb(txt, parser->send_to_plugin_data, type);

    spinlock_lock(&parser->writer.spinlock);

    ND_SOCK tmp = { .fd = parser->fd_output, };
    const char *destination = "child";
    ND_SOCK *s = parser->sock;  // try the socket
    if(!s) {
        destination = "plugin";
        s = &tmp;            // socket is not there, use the pipe
    }

    if(s->fd != -1) {
        // plugins pipe or socket (with or without SSL)

        size_t total = strlen(txt);
        ssize_t bytes = nd_sock_write_persist(s, txt, total, 100);
        if(bytes < (ssize_t)total) {
            nd_log(NDLS_DAEMON, NDLP_WARNING,
                   "PLUGINSD: cannot send command to %s (fd = %d, sent bytes = %zd out of %zu)",
                   destination, s->fd, bytes, total);
            spinlock_unlock(&parser->writer.spinlock);
            return -3;
        }

        spinlock_unlock(&parser->writer.spinlock);
        return (int)bytes;
    }

    spinlock_unlock(&parser->writer.spinlock);
    nd_log(NDLS_DAEMON, NDLP_WARNING,
           "PLUGINSD: cannot send command to %s (probably the receiver got disconnected, since no output descriptor is available)",
           destination);
    return -4;
}

// Stops the parser; for a plugin, the plugins.d worker then applies its failure
// policy (restart with backoff, or disable) - see pluginsd_worker_thread().
PARSER_RC PLUGINSD_PROTOCOL_ERROR(const char *keyword, const char *msg) {
    if(keyword && msg) {
        nd_log_limit_static_global_var(erl, 1, 0);
        nd_log_limit(&erl, NDLS_COLLECTORS, NDLP_INFO,
                     "PLUGINSD: keyword %s: %s", keyword, msg);
    }

    return PARSER_RC_ERROR;
}

void pluginsd_keywords_init(PARSER *parser, PARSER_REPERTOIRE repertoire) {
    parser_init_repertoire(parser, repertoire);

    if (repertoire & (PARSER_INIT_PLUGINSD | PARSER_INIT_STREAMING))
        pluginsd_calls_init(parser);
}

// The references of an ended scope and of an unused chart lookup are kept until the keyword returns, because the
// keyword may still use the chart after its scope ends (END, REPLAY_END).
void pluginsd_keyword_chart_refs_release(PARSER *parser) {
    rrdset_acquired_release(parser->user.st_ref.lookup);
    parser->user.st_ref.lookup = NULL;

    rrdset_acquired_release(parser->user.st_ref.released);
    parser->user.st_ref.released = NULL;
}

void parser_destroy(PARSER *parser) {
    if (unlikely(!parser))
        return;

    // 0. the chart references; a parser destroyed mid-scope still holds its scope's, so the scope ends first,
    //    while that reference keeps the chart
    pluginsd_clear_scope_chart(parser, "PARSER DESTROY", NULL);
    pluginsd_keyword_chart_refs_release(parser);
    rrdset_acquired_release(parser->user.st_ref.scope);
    parser->user.st_ref.scope = NULL;
    pluginsd_chart_owner_release_all(parser);

    // 1. a RESULT_BEGIN..END span cut short by death: release the stashed
    //    item (forcing a 2xx code to 503 - a truncated stream must not report
    //    success) so the sweep below can deliver it and the dictionary is not
    //    queued-for-destruction forever behind our reference
    pluginsd_calls_release_deferred(parser);

    // 2. mark the transport dead and drain the dispatchers: after this no
    //    execute/cancel/progress/GC holds or can acquire the parser.
    //    Drain-safety (streaming): this runs UNDER rrdhost_receiver_lock
    //    (rrdhost_clear_receiver), which is safe because no dispatcher send
    //    path takes the receiver lock (send_to_child takes only its own
    //    spinlock; the opcode path takes the stream-thread queue) - and it is
    //    LOAD-BEARING the other way too: the remaining child-directed senders
    //    (command-nodeid, stream-path) send under the receiver lock and are
    //    serialized with this drain by that same lock. Moving parser_destroy
    //    out of the receiver lock would expose them to the freed parser; a
    //    future send path taking the receiver lock would deadlock this drain.
    //    Both directions are constraints.
    if(parser->inflight.transport)
        nrpc_transport_mark_dead_and_drain(parser->inflight.transport);

    // 3. destroy the container: pre-destroy drain + the destroy-time 503
    //    sweep answer every caller still waiting on this plugin
    pluginsd_calls_cleanup(parser);

    // the pin of the host a plugin has selected (pluginsd_select_host()): released only now, after the
    // functions drain above, and on every path that destroys the parser. Streaming parsers never
    // hold one - their host is set at creation and they have no HOST keyword.
    if(parser->user.host_pin)
        pluginsd_select_host(parser, NULL, false, "PARSER DESTROY");

    // 4. free the parser, THEN drop the transport's base ref: survivors
    //    (registry entries, dyncfg nodes, in-flight-call pins) keep holding a valid
    //    but dead transport until they release it; its destructor never
    //    touches the parser
    struct nrpc_transport *transport = parser->inflight.transport;
    parser->inflight.transport = NULL;

    // the vnode index owns an interned STRING per machine guid; pluginsd_process() drains it on a
    // plugin's normal teardown, this releases it on every other path
    pluginsd_vnodes_index_destroy(parser);

    freez(parser);

    if(transport)
        nrpc_transport_owner_release(transport);
}


PARSER *parser_init(struct parser_user_object *user, int fd_input, int fd_output,
                    PARSER_INPUT_TYPE flags, ND_SOCK *sock) {
    PARSER *parser;

    parser = callocz(1, sizeof(*parser));

    if(user)
        parser->user = *user;

    if(sock) {
        parser->fd_input = sock->fd;
        parser->fd_output = sock->fd;
        parser->sock = sock;
    }
    else {
        parser->fd_input = fd_input;
        parser->fd_output = fd_output;
    }

    parser->flags = flags;

    spinlock_init(&parser->writer.spinlock);
    return parser;
}
