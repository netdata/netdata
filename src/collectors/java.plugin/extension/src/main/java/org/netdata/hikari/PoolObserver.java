// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.hikari;

import com.zaxxer.hikari.HikariDataSource;
import com.zaxxer.hikari.HikariPoolMXBean;
import io.opentelemetry.api.GlobalOpenTelemetry;
import io.opentelemetry.api.common.Attributes;
import io.opentelemetry.api.metrics.BatchCallback;
import io.opentelemetry.api.metrics.Meter;
import io.opentelemetry.api.metrics.ObservableLongMeasurement;
import java.lang.ref.WeakReference;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicBoolean;

public final class PoolObserver {
    private static final int MAX_POOLS = 16;
    private static final int MAX_NAME = 128;
    private static final Meter METER = GlobalOpenTelemetry.getMeter("org.netdata.hikari");
    private static final ObservableLongMeasurement USAGE = METER.gaugeBuilder("netdata.hikari.connections")
            .setUnit("{connection}").ofLongs().buildObserver();
    private static final ObservableLongMeasurement PENDING = METER.gaugeBuilder("netdata.hikari.pending_requests")
            .setUnit("{request}").ofLongs().buildObserver();
    private static final ObservableLongMeasurement LIMIT = METER.gaugeBuilder("netdata.hikari.limit")
            .setUnit("{connection}").ofLongs().buildObserver();
    private static final Attributes OVERFLOW = Attributes.builder().put("pool.id", "overflow").build();
    private static final AtomicBoolean overflow = new AtomicBoolean();
    private static volatile List<Registration> pools = List.of();
    private static BatchCallback callback;

    private PoolObserver() {}

    // Called on every borrow. Publish a new list only when pool membership changes.
    public static boolean observe(HikariDataSource source) {
        List<Registration> snapshot = pools;
        for (int i = 0; i < snapshot.size(); i++) {
            if (snapshot.get(i).source.refersTo(source)) return true;
        }
        if (source.getHikariPoolMXBean() == null) return false;
        if (snapshot.size() == MAX_POOLS) {
            if (!overflow.get() && !source.isClosed()) overflow.set(true);
            return true;
        }
        register(source, name(source));
        return true;
    }

    // An application can override the method. So it runs outside the lock, and whatever it
    // does only costs the name.
    private static String name(HikariDataSource source) {
        try {
            String name = source.getPoolName();
            if (name.length() > MAX_NAME) name = name.substring(0, MAX_NAME);
            // Half a character would make the whole export invalid.
            return new String(name.getBytes(StandardCharsets.UTF_8), StandardCharsets.UTF_8);
        } catch (Throwable e) {
            return "";
        }
    }

    private static synchronized void register(HikariDataSource source, String name) {
        if (source.isClosed()) return;
        for (Registration pool : pools) {
            if (pool.source.refersTo(source)) return;
        }
        if (pools.size() == MAX_POOLS) {
            overflow.set(true);
            return;
        }
        List<Registration> updated = new ArrayList<>(pools);
        updated.add(new Registration(source, name));
        if (pools.isEmpty()) {
            callback = METER.batchCallback(PoolObserver::sample, USAGE, PENDING, LIMIT);
        }
        pools = List.copyOf(updated);
    }

    public static synchronized void remove(HikariDataSource source) {
        List<Registration> updated = new ArrayList<>(pools);
        if (!updated.removeIf(pool -> pool.source.refersTo(source))) return;
        pools = List.copyOf(updated);
        if (pools.isEmpty()) {
            // The SDK otherwise keeps this helper and its application loader alive.
            callback.close();
            callback = null;
            overflow.set(false);
        }
    }

    private static void sample() {
        for (Registration pool : pools) pool.sample();
        if (overflow.getAndSet(false)) LIMIT.record(1, OVERFLOW);
    }

    public static final class Registration {
        private final WeakReference<HikariDataSource> source;
        private final Attributes attributes;
        private final Attributes active;
        private final Attributes idle;
        private final Attributes limit;

        Registration(HikariDataSource source, String name) {
            this.source = new WeakReference<>(source);
            attributes = Attributes.builder().put("pool.id", UUID.randomUUID().toString()).build();
            active = attributes.toBuilder().put("state", "active").build();
            idle = attributes.toBuilder().put("state", "idle").build();
            // Once per export is enough. The receiver joins the measurements by ID.
            limit = name.isEmpty() ? attributes : attributes.toBuilder().put("pool.name", name).build();
        }

        void sample() {
            HikariDataSource target = source.get();
            if (target == null || target.isClosed()) {
                // A null referent prunes all collected sources, even without another borrow.
                remove(target);
                return;
            }
            HikariPoolMXBean pool = target.getHikariPoolMXBean();
            if (pool != null) {
                USAGE.record(pool.getActiveConnections(), active);
                USAGE.record(pool.getIdleConnections(), idle);
                PENDING.record(pool.getThreadsAwaitingConnection(), attributes);
                LIMIT.record(target.getMaximumPoolSize(), limit);
            }
        }
    }
}
