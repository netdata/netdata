// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import io.opentelemetry.api.common.AttributeKey;
import io.opentelemetry.api.common.Attributes;
import io.opentelemetry.api.metrics.LongUpDownCounter;
import io.opentelemetry.api.metrics.Meter;
import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizer;
import io.opentelemetry.sdk.common.CompletableResultCode;
import io.opentelemetry.sdk.metrics.InstrumentType;
import io.opentelemetry.sdk.metrics.SdkMeterProvider;
import io.opentelemetry.sdk.metrics.SdkMeterProviderBuilder;
import io.opentelemetry.sdk.metrics.data.AggregationTemporality;
import io.opentelemetry.sdk.metrics.data.LongPointData;
import io.opentelemetry.sdk.metrics.data.MetricData;
import io.opentelemetry.sdk.metrics.export.CollectionRegistration;
import io.opentelemetry.sdk.metrics.export.MetricReader;
import java.lang.reflect.Proxy;
import java.util.Map;
import java.util.Set;
import java.util.function.BiFunction;
import java.util.stream.Collectors;

/** Standalone checks using the pinned extension build's compile classpath. */
public final class HttpViewsTest {
    private static final AttributeKey<Long> STATUS = AttributeKey.longKey("http.response.status_code");
    private static final AttributeKey<String> METHOD = AttributeKey.stringKey("http.request.method");

    private static void require(boolean condition, Object actual) {
        if (!condition) throw new AssertionError(actual);
    }

    private static final class Reader implements MetricReader {
        private CollectionRegistration source;

        @Override public void register(CollectionRegistration registration) {
            source = registration;
        }

        @Override public AggregationTemporality getAggregationTemporality(InstrumentType type) {
            return AggregationTemporality.CUMULATIVE;
        }

        @Override public CompletableResultCode forceFlush() {
            return CompletableResultCode.ofSuccess();
        }

        @Override public CompletableResultCode shutdown() {
            return CompletableResultCode.ofSuccess();
        }

        Map<String, MetricData> export() {
            return source.collectAllMetrics().stream().collect(Collectors.toMap(MetricData::getName, m -> m));
        }
    }

    @SuppressWarnings("unchecked")
    private static SdkMeterProvider provider(Reader reader) {
        SdkMeterProviderBuilder builder = SdkMeterProvider.builder().registerMetricReader(reader);
        new HttpViews().customize((AutoConfigurationCustomizer) Proxy.newProxyInstance(
                HttpViewsTest.class.getClassLoader(), new Class<?>[] {AutoConfigurationCustomizer.class},
                (target, method, args) -> {
                    require(method.getName().equals("addMeterProviderCustomizer"), method);
                    ((BiFunction<SdkMeterProviderBuilder, Object, SdkMeterProviderBuilder>) args[0])
                            .apply(builder, null);
                    return target;
                }));
        return builder.build();
    }

    /** What the HTTP instrumentation of the agent measures, with some of its attributes. */
    private static void testExportedMetrics() {
        Reader reader = new Reader();
        try (SdkMeterProvider provider = provider(reader)) {
            Meter meter = provider.get("io.opentelemetry.tomcat-10.0");
            LongUpDownCounter active = meter.upDownCounterBuilder("http.server.active_requests").build();
            for (String method : new String[] {"GET", "POST", "PUT"}) active.add(1, Attributes.of(METHOD, method));
            active.add(-1, Attributes.of(METHOD, "GET"));
            for (long status : new long[] {200, 503}) {
                meter.histogramBuilder("http.server.request.duration").build()
                        .record(0.02, Attributes.of(METHOD, "GET", STATUS, status));
            }
            meter.histogramBuilder("http.server.request.body.size").build().record(100);
            meter.histogramBuilder("http.server.response.body.size").build().record(100);
            meter.gaugeBuilder("netdata.agent.loaded").build().set(1);

            Map<String, MetricData> export = reader.export();
            require(export.keySet().equals(
                    Set.of("netdata.http.summary", "netdata.http.active", "netdata.agent.loaded")), export.keySet());
            Set<Attributes> statuses = export.get("netdata.http.summary").getHistogramData().getPoints().stream()
                    .map(point -> point.getAttributes()).collect(Collectors.toSet());
            require(statuses.equals(Set.of(Attributes.of(STATUS, 200L), Attributes.of(STATUS, 503L))), statuses);
            var points = export.get("netdata.http.active").getLongSumData().getPoints();
            require(points.size() == 1, points);
            LongPointData point = points.iterator().next();
            require(point.getValue() == 2 && point.getAttributes().isEmpty(), point);
        }
    }

    public static void main(String[] args) {
        testExportedMetrics();
    }
}
