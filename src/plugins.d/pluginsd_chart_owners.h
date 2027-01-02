// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PLUGINSD_CHART_OWNERS_H
#define NETDATA_PLUGINSD_CHART_OWNERS_H

#include "pluginsd_parser.h"

// Every external plugin has its own parser thread, and the collection state of a chart (its dimension cache, its
// counters, its metadata) supports one writer. So a chart belongs to the first plugin that defines or collects it,
// until that plugin makes the chart obsolete or exits. What another plugin sends for the chart is ignored.
//
// The owners are kept by host and chart id, not in RRDSET, so that the owner is known before the chart is created and
// before it is looked up. Streaming receivers are not here: a host has one receiver.

// Returns false when the chart belongs to another plugin, or when this plugin was refused the chart and has not
// defined it again: the chart may be free by then, but it does not have the dimensions of this plugin.
bool pluginsd_chart_owner_claim(PARSER *parser, RRDHOST *host, const char *chart_id, const char *keyword);

void pluginsd_chart_owner_release(PARSER *parser, RRDHOST *host, const char *chart_id);

// mark the charts of this plugin on host as obsolete
void pluginsd_chart_owner_obsolete_all(PARSER *parser, RRDHOST *host);

// the plugin stopped; its scope must have ended
void pluginsd_chart_owner_release_all(PARSER *parser);

#endif //NETDATA_PLUGINSD_CHART_OWNERS_H
