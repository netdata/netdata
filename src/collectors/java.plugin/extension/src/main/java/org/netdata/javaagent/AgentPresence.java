// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import io.opentelemetry.api.GlobalOpenTelemetry;
import io.opentelemetry.javaagent.extension.AgentListener;
import io.opentelemetry.sdk.autoconfigure.AutoConfiguredOpenTelemetrySdk;

/** Exports one constant, so that an application without traffic and pools shows a working agent. */
public final class AgentPresence implements AgentListener {
    @Override
    public void afterAgent(AutoConfiguredOpenTelemetrySdk sdk) {
        GlobalOpenTelemetry.getMeter("org.netdata.agent")
                .gaugeBuilder("netdata.agent.loaded")
                .ofLongs()
                .buildWithCallback(measurement -> measurement.record(1));
    }
}
