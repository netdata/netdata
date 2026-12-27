// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_DEMAND_RUST_TEST_H
#define NETDATA_DEMAND_RUST_TEST_H

#include "database/rrd.h"
#include "netdata-agent.h"

// The steps ND_AGENT_CASES_STEP_ADD_SAMPLES and ND_AGENT_CASES_STEP_EVICT_PAGE. The storage tiers are open.
bool nd_agent_cases_samples_step(RRDHOST *host, nd_agent_cases_step_t step, uint32_t page);

#endif
