// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PLUGINSD_CHART_OWNERS_H
#define NETDATA_PLUGINSD_CHART_OWNERS_H

#include "pluginsd_parser.h"

// Every external plugin has its own parser thread, and the collection state of a chart (its dimension cache, its
// counters, its metadata) supports one writer. So a chart belongs to the first plugin that defines or collects it,
// until it ends its use of the chart after making it obsolete, or exits. What another plugin sends for the chart is
// ignored.
//
// The owners are kept in the host by chart id, not in RRDSET, so that the owner is known before the plugin creates or
// uses the chart. They go away with the charts when the host is archived or freed, although the plugins still run.
// Streaming receivers are not here: a host has one receiver.

typedef enum {
    CHART_OWNER_MINE,
    CHART_OWNER_REFUSED,    // it belongs to another plugin, or this plugin was refused the chart and has not defined it
                            // again: it may be free by now, but it does not have the dimensions of this plugin
    CHART_OWNER_NO_CHART,   // BEGIN on a chart that does not exist; it is not claimed, so a plugin can define it
} CHART_OWNER_CLAIM;

// The plugin MUST have the host selected, here and in the release of one chart: the pin keeps the owners of the host.
// defines: the plugin sent CHART, otherwise it sent BEGIN
CHART_OWNER_CLAIM pluginsd_chart_owner_claim(PARSER *parser, RRDHOST *host, const char *chart_id, bool defines);

void pluginsd_chart_owner_release(PARSER *parser, RRDHOST *host, const char *chart_id);

// Mark the charts this plugin owns on host as obsolete, except the ones no plugin defined: they are charts of the agent.
// The host MUST be localhost, or pinned.
void pluginsd_chart_owner_obsolete_all(PARSER *parser, RRDHOST *host);

// the parser is being destroyed; its scope must have ended
void pluginsd_chart_owner_release_all(PARSER *parser);

// The host is being archived or freed. The caller has excluded its plugins, see metadata_lifetime_lock.
void pluginsd_chart_owners_destroy(RRDHOST *host);

#endif //NETDATA_PLUGINSD_CHART_OWNERS_H
