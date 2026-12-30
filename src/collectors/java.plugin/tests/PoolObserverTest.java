// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.hikari;

import com.zaxxer.hikari.HikariDataSource;
import com.zaxxer.hikari.HikariPoolMXBean;
import io.opentelemetry.api.GlobalOpenTelemetry;
import io.opentelemetry.api.OpenTelemetry;
import io.opentelemetry.api.common.AttributeKey;
import io.opentelemetry.api.common.Attributes;
import io.opentelemetry.api.metrics.BatchCallback;
import io.opentelemetry.api.metrics.DoubleGaugeBuilder;
import io.opentelemetry.api.metrics.LongGaugeBuilder;
import io.opentelemetry.api.metrics.Meter;
import io.opentelemetry.api.metrics.MeterProvider;
import io.opentelemetry.api.metrics.ObservableLongMeasurement;
import java.lang.reflect.InvocationHandler;
import java.lang.reflect.Proxy;
import java.util.ArrayList;
import java.util.List;
import java.util.Objects;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;
import net.bytebuddy.ByteBuddy;
import net.bytebuddy.dynamic.scaffold.subclass.ConstructorStrategy;

/** Standalone checks using the pinned extension build's compile classpath. */
public final class PoolObserverTest {
    private static final AttributeKey<String> NAME = AttributeKey.stringKey("pool.name");
    private static Runnable callback;
    private static final List<Measurement> measurements = new ArrayList<>();

    private record Measurement(String metric, Attributes attributes) {}

    private static <T> T proxy(Class<T> type, InvocationHandler handler) {
        return type.cast(Proxy.newProxyInstance(type.getClassLoader(), new Class<?>[] {type}, handler));
    }

    private static void installMeter() {
        Meter noop = MeterProvider.noop().get("test");
        Meter meter = proxy(Meter.class, (target, method, args) -> {
            if (method.getName().equals("gaugeBuilder")) return gauge((String) args[0]);
            if (!method.getName().equals("batchCallback")) return method.invoke(noop, args);
            if (callback != null) throw new AssertionError("duplicate callback");
            callback = (Runnable) args[0];
            return new BatchCallback() {
                @Override public void close() {
                    callback = null;
                }
            };
        });
        MeterProvider provider = proxy(MeterProvider.class, (target, method, args) -> meter);
        GlobalOpenTelemetry.set(proxy(OpenTelemetry.class, (target, method, args) -> switch (method.getName()) {
            case "getMeterProvider" -> provider;
            case "getMeter" -> meter;
            default -> method.invoke(OpenTelemetry.noop(), args);
        }));
    }

    private static DoubleGaugeBuilder gauge(String metric) {
        ObservableLongMeasurement measurement = proxy(ObservableLongMeasurement.class, (target, method, args) -> {
            measurements.add(new Measurement(metric, (Attributes) args[1]));
            return null;
        });
        LongGaugeBuilder longs = proxy(LongGaugeBuilder.class, (target, method, args) ->
                method.getName().equals("buildObserver") ? measurement : target);
        return proxy(DoubleGaugeBuilder.class, (target, method, args) ->
                method.getName().equals("ofLongs") ? longs : target);
    }

    private static final class Source extends HikariDataSource {
        int samples;
        HikariPoolMXBean bean = proxy(HikariPoolMXBean.class, (target, method, args) -> {
            if (method.getName().equals("getActiveConnections")) samples++;
            return 0;
        });

        @Override public HikariPoolMXBean getHikariPoolMXBean() {
            return bean;
        }

        @Override public String getPoolName() {
            if (super.getPoolName() == null) throw new IllegalStateException("no name");
            return super.getPoolName();
        }
    }

    private static void borrowWithoutRegistryLock(Source source) throws Exception {
        FutureTask<Boolean> borrow = new FutureTask<>(() -> PoolObserver.observe(source));
        synchronized (PoolObserver.class) {
            new Thread(borrow).start();
            if (!borrow.get(3, TimeUnit.SECONDS)) throw new AssertionError("unexpected retry");
        }
    }

    // A name appears once per export, and no name can break the borrow or the export.
    private static void checkName(String name, String expected) {
        Source source = new Source();
        if (name != null) source.setPoolName(name);
        PoolObserver.observe(source);
        measurements.clear();
        callback.run();
        if (measurements.size() != 4) throw new AssertionError("incomplete sample: " + measurements);
        for (Measurement m : measurements) {
            String want = m.metric().equals("netdata.hikari.limit") ? expected : null;
            if (!Objects.equals(m.attributes().get(NAME), want)) {
                throw new AssertionError("expected name " + want + ": " + m);
            }
        }
        source.close();
        PoolObserver.remove(source);
    }

    private static void checkLoaderIsolation() throws Exception {
        var matcher = new HikariModule().classLoaderMatcher();
        if (matcher.matches(null) || matcher.matches(ClassLoader.getSystemClassLoader())) {
            throw new AssertionError("instrumented unrelated loader");
        }
        var constructor = new ByteBuddy()
                .subclass(ClassLoader.class, ConstructorStrategy.Default.IMITATE_SUPER_CLASS_OPENING)
                .name("org.springframework.boot.loader.launch.LaunchedClassLoader")
                .make().load(PoolObserverTest.class.getClassLoader()).getLoaded()
                .getConstructor(ClassLoader.class);
        ClassLoader application = constructor.newInstance(ClassLoader.getSystemClassLoader());
        ClassLoader sibling = constructor.newInstance(ClassLoader.getSystemClassLoader());
        if (matcher.matches(constructor.newInstance(application)) || !matcher.matches(application)
                || matcher.matches(sibling) || !matcher.matches(application)) {
            throw new AssertionError("expected one top-level application loader");
        }
    }

    public static void main(String[] args) throws Exception {
        installMeter();
        Source[] sources = new Source[17];
        for (int i = 0; i < sources.length; i++) {
            sources[i] = new Source();
            PoolObserver.observe(sources[i]);
        }
        callback.run();
        if (sources[15].samples != 1 || sources[16].samples != 0) throw new AssertionError("pool budget");
        borrowWithoutRegistryLock(sources[0]);
        borrowWithoutRegistryLock(sources[16]);
        sources[0].close();
        PoolObserver.remove(sources[0]);
        PoolObserver.observe(sources[16]);
        callback.run();
        if (sources[16].samples != 1) throw new AssertionError("slot not reused");
        for (Source source : sources) {
            source.close();
            PoolObserver.remove(source);
        }
        if (callback != null) throw new AssertionError("callback retained after close");
        Source replacement = new Source();
        PoolObserver.observe(replacement);
        callback.run();
        if (replacement.samples != 1) throw new AssertionError("no replacement sample");
        replacement.close();
        callback.run();
        if (callback != null) throw new AssertionError("callback retained after pruning");
        checkName("orders", "orders");
        checkName("", null);
        checkName(null, null);
        checkName("x".repeat(200), "x".repeat(128));
        // The limit cuts the last character in half.
        checkName("x".repeat(127) + "\uD83D\uDE00", "x".repeat(127) + "?");
        checkLoaderIsolation();
        System.out.println("Pool callback, registration limit and replacement checks passed");
    }
}
