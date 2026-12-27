// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizer;
import io.opentelemetry.sdk.autoconfigure.spi.AutoConfigurationCustomizerProvider;
import io.opentelemetry.sdk.resources.Resource;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Map;
import java.util.concurrent.locks.LockSupport;

/**
 * Names this process in every export, so that one settings file serves all JVMs. java.plugin checks
 * the name against the owner of the connection and /proc.
 */
public final class ProcessIdentity implements AutoConfigurationCustomizerProvider {
    static final String HEADER = "x-netdata-java-process";
    static final String THREAD = "netdata-agent";

    @Override
    public void customize(AutoConfigurationCustomizer customizer) {
        startNamedThread();
        customizer.addPropertiesCustomizer(config -> headers());
        // Do not export the default process, host or command-line metadata.
        customizer.addResourceCustomizer((resource, config) -> Resource.empty());
    }

    /** Any account can see the name of this idle thread in /proc, even when no export arrives. */
    static void startNamedThread() {
        Thread thread = new Thread(null, () -> {
            while (true) {
                LockSupport.park();
                // Clear an interrupt by the application. Otherwise park would return at once from then on.
                Thread.interrupted();
            }
        }, THREAD, 0, false);
        thread.setDaemon(true);
        thread.setContextClassLoader(null);
        thread.start();
    }

    private static Map<String, String> headers() {
        try {
            String stat = new String(Files.readAllBytes(Path.of("/proc/self/stat")), StandardCharsets.ISO_8859_1);
            return Map.of("otel.exporter.otlp.metrics.headers", HEADER + "=" + processId(stat));
        } catch (IOException e) {
            // An exception would print a stack trace to the application's output.
            // java.plugin refuses exports without a process.
            return Map.of();
        }
    }

    /** Returns the PID and the start time. The command name between them can contain anything. */
    static String processId(String stat) {
        String[] fields = stat.substring(stat.lastIndexOf(')') + 2).split(" ");
        return stat.substring(0, stat.indexOf(' ')) + ":" + fields[19];
    }
}
