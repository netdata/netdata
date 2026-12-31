// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizer;
import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizerProvider;
import io.opentelemetry.sdk.metrics.Aggregation;
import io.opentelemetry.sdk.metrics.InstrumentSelector;
import io.opentelemetry.sdk.metrics.View;
import java.util.List;
import java.util.Set;

/** Aggregate before the SDK applies cardinality limits to individual series. */
public final class HttpViews implements AutoConfigurationCustomizerProvider {
    @Override
    public void customize(AutoConfigurationCustomizer customizer) {
        customizer.addMeterProviderCustomizer((builder, config) -> {
            builder.registerView(server("request.duration"), View.builder()
                    .setName("netdata.http.summary")
                    .setAttributeFilter(Set.of("http.response.status_code"))
                    .setAggregation(Aggregation.explicitBucketHistogram(List.of(
                            0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25,
                            0.5, 0.75, 1.0, 2.5, 5.0, 7.5, 10.0)))
                    // Room for 100..599 and responses without a status.
                    .setCardinalityLimit(512)
                    .build());
            builder.registerView(server("active_requests"), View.builder()
                    .setName("netdata.http.active")
                    .setAttributeFilter(Set.of())
                    .build());
            // The setting for the active requests adds metrics that no chart shows, such as the
            // sizes of requests. This doesn't touch the two views above, because an instrument is
            // exported once for each of its views.
            builder.registerView(server("*"), View.builder()
                    .setAggregation(Aggregation.drop())
                    .build());
            return builder;
        });
    }

    private static InstrumentSelector server(String metric) {
        return InstrumentSelector.builder()
                .setName("http.server." + metric)
                .build();
    }
}
