// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import io.opentelemetry.api.common.AttributeKey;
import io.opentelemetry.api.common.Attributes;
import io.opentelemetry.api.common.AttributesBuilder;
import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizer;
import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizerProvider;
import io.opentelemetry.sdk.metrics.Aggregation;
import io.opentelemetry.sdk.metrics.InstrumentSelector;
import io.opentelemetry.sdk.metrics.View;
import io.opentelemetry.sdk.resources.Resource;
import java.util.List;
import java.util.Set;

/** Aggregate before the SDK applies cardinality limits to individual series. */
public final class HttpViews implements AutoConfigurationCustomizerProvider {
    @Override
    public void customize(AutoConfigurationCustomizer customizer) {
        // Do not export the default process, host or command-line metadata.
        customizer.addResourceCustomizer((resource, config) -> {
            AttributesBuilder identity = Attributes.builder();
            for (String name : List.of("service.name", "service.instance.id")) {
                AttributeKey<String> key = AttributeKey.stringKey(name);
                String value = resource.getAttribute(key);
                if (value != null) {
                    identity.put(key, value);
                }
            }
            return Resource.create(identity.build());
        });
        customizer.addMeterProviderCustomizer((builder, config) -> {
            InstrumentSelector requests = InstrumentSelector.builder()
                    .setName("http.server.request.duration")
                    .build();
            builder.registerView(requests, View.builder()
                    .setName("netdata.http.summary")
                    .setAttributeFilter(Set.of("http.response.status_code"))
                    .setAggregation(Aggregation.explicitBucketHistogram(List.of(
                            0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25,
                            0.5, 0.75, 1.0, 2.5, 5.0, 7.5, 10.0)))
                    // Room for 100..599 and responses without a status.
                    .setCardinalityLimit(512)
                    .build());
            return builder;
        });
    }
}
