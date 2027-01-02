// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_HEALTH_SILENCERS_H
#define NETDATA_HEALTH_SILENCERS_H

#include "health.h"

typedef struct silencer {
    char *alarms;
    SIMPLE_PATTERN *alarms_pattern;

    char *hosts;
    SIMPLE_PATTERN *hosts_pattern;

    char *contexts;
    SIMPLE_PATTERN *contexts_pattern;

    char *charts;
    SIMPLE_PATTERN *charts_pattern;

    struct silencer *next;
} SILENCER;

typedef enum silence_type {
    STYPE_NONE,
    STYPE_DISABLE_ALARMS,
    STYPE_SILENCE_NOTIFICATIONS
} SILENCE_TYPE;

typedef struct silencers {
    int all_alarms;
    SILENCE_TYPE stype;
    SILENCER *silencers;
} SILENCERS;

extern SILENCERS *silencers;

SILENCER *create_silencer(void);
void health_silencers_add(SILENCER *silencer);
SILENCER * health_silencers_addparam(SILENCER *silencer, char *key, char *value);
int health_initialize_global_silencers();

void free_silencers(SILENCER *t);

void health_silencers2json(BUFFER *wb);
void health_silencers2file(BUFFER *wb);

struct web_client;
int web_client_api_request_v1_mgmt_health(RRDHOST *host, struct web_client *w, char *url);

const char *health_silencers_filename(void);
void health_set_silencers_filename(void);
void health_silencers_init(void);
SILENCE_TYPE health_silencers_check_silenced(RRDCALC *rc, const char *host);
int health_silencers_update_disabled_silenced(RRDHOST *host, RRDCALC *rc);
void health_silencers_log_change(RRDHOST *host, STRING *alert_name, uint32_t old_flags, uint32_t new_flags);
bool health_silencers_all_alarms_disabled(void);

#endif //NETDATA_HEALTH_SILENCERS_H
