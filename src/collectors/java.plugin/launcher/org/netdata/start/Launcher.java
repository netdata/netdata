// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.start;

import java.io.BufferedReader;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.lang.instrument.Instrumentation;
import java.lang.management.ManagementFactory;
import java.net.URL;
import java.net.URLClassLoader;
import java.nio.charset.StandardCharsets;
import java.nio.file.DirectoryStream;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Locale;
import java.util.concurrent.locks.LockSupport;
import java.util.zip.CRC32;

/**
 * The launch option names this class. It starts the OpenTelemetry agent in applications that Netdata
 * supports, and does nothing in any other JVM.
 *
 * <p>The application must start whatever is wrong here. The JVM ends when something is thrown out of
 * premain, or when it does not know the class file version. So nothing gets out, and this runs on Java 8.
 * The output belongs to the application, so nothing is printed.
 */
public final class Launcher {
    private static final String AGENT = "opentelemetry-javaagent.jar";
    private static final String SETTINGS = "opentelemetry-javaagent.properties";
    /** The thread that the Netdata extension starts. */
    private static final String AGENT_THREAD = "netdata-agent";

    /** The files of the bundle are incomplete or from another version. */
    private static final String BUNDLE = "BUNDLE";
    private static final String MEMORY = "MEMORY";
    /** The agent did not start. */
    private static final String FAILED = "FAILED";

    /** The helper has the same limit before a load into a running JVM. */
    private static final long MINIMUM_FREE = 96L << 20;

    private static boolean called;
    /** Stays open, because the agent has the settings by the number of this descriptor. */
    private static InputStream settings;

    private Launcher() {}

    public static void premain(String arguments, Instrumentation instrumentation) {
        String refusal;
        try {
            // JDK tools and programs that the application starts inherit the option.
            if (called || !isJarLaunch()
                    || !Eligibility.supportedVersion(System.getProperty("java.specification.version"))) return;
            called = true;
            refusal = start(instrumentation);
        } catch (Throwable e) {
            refusal = FAILED;
        }
        try {
            if (refusal != null) leaveReason(refusal);
        } catch (Throwable ignored) {
            // Then the application runs without an explanation.
        }
    }

    private static boolean isJarLaunch() {
        String jar = System.getProperty("java.class.path", "");
        return jar.endsWith(".jar") && (System.getProperty("sun.java.command", "") + " ").startsWith(jar + " ");
    }

    /** Starts the agent or returns why not. */
    private static String start(Instrumentation instrumentation) throws Exception {
        Path launcher =
                Paths.get(Launcher.class.getProtectionDomain().getCodeSource().getLocation().toURI()).toRealPath();
        if (!Eligibility.supportedJVM(System.getProperties())) return Eligibility.JDK;
        if (!Eligibility.compatibleProperties(System.getProperties())) return Eligibility.CONFIG;
        String refusal = Eligibility.refuseVariables(System.getenv().entrySet(), launcher);
        if (refusal != null) return refusal;
        try {
            if (Eligibility.hasOtherAgent(ManagementFactory.getRuntimeMXBean().getInputArguments(), launcher)) {
                return Eligibility.CONFIG;
            }
        } catch (LinkageError e) {
            return Eligibility.JDK; // A runtime without the module java.management.
        }
        if (!Eligibility.supportedJar(Paths.get(System.getProperty("java.class.path")))) return Eligibility.STACK;
        long maximumHeap = Runtime.getRuntime().maxMemory();
        if (!hasMemory(Paths.get("/proc"), Paths.get("/sys/fs/cgroup"), maximumHeap)) return MEMORY;

        Path bundle = launcher.getParent();
        if (!isComplete(bundle)) return BUNDLE;
        String held = holdSettings(bundle.resolve(SETTINGS));
        if (held == null) return BUNDLE;
        // Not on the class path of the application. The agent adds itself to the boot loader.
        try (URLClassLoader loader = new URLClassLoader(new URL[] {bundle.resolve(AGENT).toUri().toURL()}, null)) {
            loader.loadClass("io.opentelemetry.javaagent.OpenTelemetryAgent")
                    .getMethod("premain", String.class, Instrumentation.class)
                    .invoke(null, "otel.javaagent.configuration-file=" + held, instrumentation);
        }
        // The agent does not report a failure.
        return hasAgentThread() ? null : FAILED;
    }

    /**
     * Compares the files next to the launcher with the list that the build has put into the launcher. An
     * install replaces one file after the other, so they can be from two versions for a moment.
     */
    static boolean isComplete(Path bundle) throws IOException {
        try (InputStream list = Launcher.class.getResourceAsStream("bundle");
                BufferedReader files = new BufferedReader(new InputStreamReader(list, StandardCharsets.US_ASCII))) {
            for (String line; (line = files.readLine()) != null;) {
                String[] file = line.split(" ", 2);
                if (!file[0].equals(checksum(bundle.resolve(file[1])))) return false;
            }
            return true;
        }
    }

    /** Returns null for a file that cannot be read. */
    public static String checksum(Path file) {
        CRC32 checksum = new CRC32();
        try (InputStream input = Files.newInputStream(file)) {
            byte[] buffer = new byte[1 << 16];
            for (int size; (size = input.read(buffer)) >= 0;) checksum.update(buffer, 0, size);
        } catch (IOException e) {
            return null;
        }
        return Long.toHexString(checksum.getValue());
    }

    /**
     * Opens the settings and returns a path that stays valid when the file is replaced or removed, or null.
     * Without its settings, the agent would send all telemetry to its default address.
     */
    private static String holdSettings(Path file) throws IOException {
        try {
            settings = new FileInputStream(file.toFile());
        } catch (IOException e) {
            return null;
        }
        try (DirectoryStream<Path> descriptors = Files.newDirectoryStream(Paths.get("/proc/self/fd"))) {
            for (Path descriptor : descriptors) {
                try {
                    if (Files.readSymbolicLink(descriptor).equals(file)) return descriptor.toString();
                } catch (IOException ignored) {
                    // Another descriptor has closed meanwhile.
                }
            }
        }
        return null;
    }

    /**
     * Checks the host and every memory limit around the process. The heap counts as fully used, because
     * the application has just started. Unreadable or unexpected values count as too little memory. So does a
     * cgroup namespace of the application, because it hides the limits above. Then the process is at the root.
     */
    static boolean hasMemory(Path proc, Path cgroups, long maximumHeap) {
        try {
            if (availableMemory(proc) - maximumHeap < MINIMUM_FREE) return false;
            String groups = read(proc.resolve("self/cgroup"));
            if (!groups.startsWith("0::/") || groups.length() == 4) return false;
            for (Path group = cgroups.resolve(groups.substring(4)); ; group = group.getParent()) {
                // Only the root of a namespace, such as the one of a container with a whole system, has limits.
                if (group.equals(cgroups) && !Files.exists(group.resolve("memory.max"))) return true;
                // Above memory.high, the kernel slows the application down until it hardly runs.
                long limit = Math.min(readLimit(group.resolve("memory.max")), readLimit(group.resolve("memory.high")));
                if (limit != Long.MAX_VALUE) {
                    long used = Long.parseLong(read(group.resolve("memory.current")));
                    if (limit - used - maximumHeap < MINIMUM_FREE) return false;
                }
                if (group.equals(cgroups)) return true;
            }
        } catch (IOException | RuntimeException e) {
            return false;
        }
    }

    private static long readLimit(Path file) throws IOException {
        String limit = read(file);
        return limit.equals("max") ? Long.MAX_VALUE : Long.parseLong(limit);
    }

    private static long availableMemory(Path proc) throws IOException {
        for (String line : read(proc.resolve("meminfo")).split("\n")) {
            if (line.startsWith("MemAvailable:")) return Long.parseLong(line.split(" +")[1]) << 10;
        }
        return 0;
    }

    private static String read(Path file) throws IOException {
        return new String(Files.readAllBytes(file), StandardCharsets.UTF_8).trim();
    }

    private static boolean hasAgentThread() {
        Thread[] threads = new Thread[Thread.activeCount() + 64];
        int count = Thread.enumerate(threads);
        for (int i = 0; i < count; i++) {
            if (threads[i].getName().equals(AGENT_THREAD)) return true;
        }
        return false;
    }

    /** Leaves an idle thread. java.plugin finds its name in /proc, which holds 15 characters of it. */
    private static void leaveReason(String refusal) {
        Thread thread = new Thread(null, new Runnable() {
            @Override
            public void run() {
                while (true) {
                    LockSupport.park();
                    // Clear an interrupt by the application. Otherwise park would return at once from then on.
                    Thread.interrupted();
                }
            }
        }, "netdata-" + refusal.toLowerCase(Locale.ROOT));
        thread.setDaemon(true);
        thread.setContextClassLoader(null);
        thread.start();
    }
}
