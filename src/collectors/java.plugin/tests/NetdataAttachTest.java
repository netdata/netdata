// SPDX-License-Identifier: GPL-3.0-or-later

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.Properties;
import java.util.jar.JarEntry;
import java.util.jar.JarOutputStream;
import java.util.jar.Manifest;
import org.netdata.start.Eligibility;
import org.netdata.start.Memory;

/** Standalone checks. Does not contact a JVM or require elevated privileges. */
public final class NetdataAttachTest {
    private static void require(boolean condition) {
        if (!condition) throw new AssertionError();
    }

    private static void testArchive(String boot, String mvc, String tomcat, String hikari,
                                    boolean supported, String... extra) throws Exception {
        testArchive(Map.of(), boot, mvc, tomcat, hikari, supported, extra);
    }

    private static void testArchive(Map<String, String> changes, String boot, String mvc, String tomcat, String hikari,
                                    boolean supported, String... extra) throws Exception {
        Path file = Files.createTempFile("netdata-attach", ".jar");
        try {
            var manifest = new Manifest();
            var attributes = manifest.getMainAttributes();
            attributes.putValue("Manifest-Version", "1.0");
            attributes.putValue("Main-Class", "org.springframework.boot.loader.launch.JarLauncher");
            attributes.putValue("Spring-Boot-Version", boot);
            changes.forEach(attributes::putValue);
            try (var jar = new JarOutputStream(Files.newOutputStream(file), manifest)) {
                for (String module : new String[] {"spring-boot-" + boot, "spring-boot-autoconfigure-" + boot,
                        "spring-webmvc-" + mvc, "tomcat-embed-core-" + tomcat, "HikariCP-" + hikari}) {
                    jar.putNextEntry(new JarEntry("BOOT-INF/lib/" + module + ".jar"));
                    jar.closeEntry();
                }
                for (String module : extra) {
                    jar.putNextEntry(new JarEntry("BOOT-INF/lib/" + module + ".jar"));
                    jar.closeEntry();
                }
            }
            require(Eligibility.supportedJar(file) == supported);
        } finally {
            Files.delete(file);
        }
    }

    private static void testApplications() throws Exception {
        testArchive("3.2.11", "6.1.14", "10.1.31", "5.0.1", true);
        testArchive("3.2.12", "6.1.15", "10.1.33", "5.0.1", true);
        testArchive("3.3.12", "6.1.20", "10.1.41", "5.1.0", true);
        testArchive("3.3.13", "6.1.21", "10.1.42", "5.1.0", true);
        testArchive("3.4.11", "6.2.12", "10.1.48", "5.1.0", true);
        testArchive("3.4.12", "6.2.14", "10.1.49", "5.1.0", true);
        testArchive("3.5.7", "6.2.12", "10.1.48", "6.3.3", true);
        testArchive("3.5.8", "6.2.14", "10.1.49", "6.3.3", true);
        testArchive("4.0.1", "7.0.2", "11.0.15", "7.0.2", true);
        testArchive("4.0.2", "7.0.3", "11.0.15", "7.0.2", true);

        testArchive("3.5.6", "6.2.12", "10.1.48", "6.3.3", false);
        testArchive("3.5.7", "6.2.13", "10.1.48", "6.3.3", false);
        testArchive("3.5.7", "6.2.12", "10.1.49", "6.3.3", false);
        testArchive("3.5.7", "6.2.12", "10.1.48", "6.3.2", false);
        testArchive("4.0.2", "7.0.2", "11.0.15", "7.0.2", false);
        for (String other : new String[]{"spring-boot-3.5.7", "spring-webmvc-6.2.12",
                "tomcat-embed-core-10.1.48", "HikariCP-5.1.0"}) {
            testArchive("3.5.8", "6.2.14", "10.1.49", "6.3.3", false, other);
        }
        // A launch that Netdata does not know, and an application that brings its own agent.
        var changes = Map.of("Main-Class", "org.example.Main", "Launcher-Agent-Class", "org.example.Agent");
        for (var change : changes.entrySet()) {
            testArchive(Map.ofEntries(change), "3.5.8", "6.2.14", "10.1.49", "6.3.3", false);
        }
    }

    private static String refuse(String environment, Path launcher) throws Exception {
        return Eligibility.refuseVariables(NetdataAttach.parseEnvironment(environment), launcher);
    }

    private static void testConfiguration() throws Exception {
        require(refuse("", null) == null);
        require(refuse("PATH=/usr/bin\0EMPTY=\0", null) == null);
        for (String key : new String[]{"OTEL_METRICS_EXPORTER", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS",
                "otel.javaagent.configuration-file"}) {
            require("CONFIG".equals(refuse("JDK_JAVA_OPTIONS=x\0ABC=1\0" + key + "=other\0", null)));
        }
        Path launcher = Files.createTempFile("netdata-java-start", ".jar");
        try {
            Path link = launcher.resolveSibling(launcher.getFileName() + ".link");
            Files.createSymbolicLink(link, launcher);
            try {
                for (Path path : new Path[]{launcher, link}) {
                    require(refuse("JDK_JAVA_OPTIONS=-javaagent:" + path + "\0", launcher) == null);
                    // Nothing that is already there may be taken over.
                    require("OPTIONS".equals(refuse("JDK_JAVA_OPTIONS=-javaagent:" + path + "\0", null)));
                }
            } finally {
                Files.delete(link);
            }
            for (String value : new String[]{"", "-Xmx1g", "-javaagent:", "-javaagent:/missing.jar",
                    "-javaagent:" + launcher + "=x", "-javaagent:" + launcher + " -Xmx1g", launcher.toString()}) {
                require("OPTIONS".equals(refuse("JDK_JAVA_OPTIONS=" + value + "\0", launcher)));
                // One value of two can be hidden behind the other.
                require("OPTIONS".equals(refuse("JDK_JAVA_OPTIONS=" + value + "\0JDK_JAVA_OPTIONS=-javaagent:"
                        + launcher + "\0", launcher)));
            }
        } finally {
            Files.delete(launcher);
        }
        for (String incomplete : new String[]{"PATH=/usr/bin", "PATH\0", "=x\0"}) {
            try {
                NetdataAttach.parseEnvironment(incomplete);
                throw new AssertionError("Incomplete environment accepted");
            } catch (IOException expected) {
                // The missing part could be a setting.
            }
        }
        Properties system = new Properties();
        require(Eligibility.compatibleProperties(system));
        for (String key : new String[]{"otel.javaagent.configuration-file", "OTEL.EXPORTER.OTLP.HEADERS",
                "otel-instrumentation-common-default-enabled", "java.security.manager"}) {
            system.setProperty(key, "");
            require(!Eligibility.compatibleProperties(system));
            system.remove(key);
        }
        system.setProperty("java.security.manager", "disallow");
        require(Eligibility.compatibleProperties(system));
    }

    private static void testRuntimes() throws Exception {
        String temurin = "IMPLEMENTOR=\"Eclipse Adoptium\"\nJAVA_VERSION=\"21.0.12.1\"\nMODULES=\"java.base\"\n";
        require(NetdataAttach.supportedRuntime(temurin));
        require(NetdataAttach.supportedRuntime("JAVA_VERSION=\"25\"\n"));
        require(NetdataAttach.supportedRuntime("IMPLEMENTOR=\"Debian\"\nJAVA_VERSION=\"21.0.9\"\n"));
        for (String release : new String[]{"", "IMPLEMENTOR=\"Eclipse Adoptium\"\n", "JAVA_VERSION=\"1.8.0_472\"\n",
                "JAVA_VERSION=\"24.0.2\"\n", "IMPLEMENTOR=\"Debian\"\nJAVA_VERSION=\"17.0.17\"\n",
                "IMPLEMENTOR=\"Other\"\nJAVA_VERSION=\"21.0.9\"\n"}) {
            require(!NetdataAttach.supportedRuntime(release));
        }

        // What procfs shows of a process: its program and its root directory.
        Path proc = Files.createTempDirectory("netdata-attach");
        Path release = proc.resolve("root/jdk/release");
        Path program = proc.resolve("exe");
        try {
            Files.createDirectories(release.getParent());
            Files.createSymbolicLink(program, Path.of("/jdk/bin/java"));
            require("JDK".equals(NetdataAttach.examine(proc, Path.of("/launcher.jar"))));
            require("INSTRUMENT".equals(NetdataAttach.examine(proc, null))); // A load asks the JVM for its version.
            Files.writeString(release, "JAVA_VERSION=\"24.0.2\"\n");
            require("JDK".equals(NetdataAttach.examine(proc, null)));
            Files.writeString(release, temurin);
            require("INSTRUMENT".equals(NetdataAttach.examine(proc, null)));
        } finally {
            for (Path path : List.of(program, release, release.getParent(), proc.resolve("root"), proc)) {
                Files.deleteIfExists(path);
            }
        }
    }

    private static void testLaunches() throws Exception {
        var environment = NetdataAttach.parseEnvironment("PATH=/usr/bin\0");
        require(NetdataAttach.refuseLaunch(List.of("-Xmx1g", "-Xshare:auto", "-Xshare:off",
                "-XX:SharedArchiveFile=a.jsa", "-XX:-AutoCreateSharedArchive",
                "-Dx=-XX:ArchiveClassesAtExit=a.jsa", "-Dy", "-Djava.security.manager=disallow"), environment, null) == null);
        for (String option : new String[]{"-Xshare:dump", "-Xshare:on", "-XX:ArchiveClassesAtExit=a.jsa",
                "-XX:+AutoCreateSharedArchive", "-XX:+RecordDynamicDumpInfo", "-XX:+DumpSharedSpaces",
                "-XX:+DynamicDumpSharedSpaces", "-XX:VMOptionsFile=a", "-XX:Flags=a", "-XX:AOTMode=on",
                "-XX:AOTCacheOutput=a.aot", "-XX:+AOTClassLinking"}) {
            require("ARCHIVE".equals(NetdataAttach.refuseLaunch(List.of(option, "-Xmx1g"), environment, null)));
        }
        for (String option : new String[]{"-Djava.security.manager", "-Djava.security.manager=allow", "-Dotel.x=y",
                "-javaagent:other.jar", "-agentlib:jdwp=server=y"}) {
            require("CONFIG".equals(NetdataAttach.refuseLaunch(List.of("-Xmx1g", option), environment, null)));
        }
        require("OPTIONS".equals(NetdataAttach.refuseLaunch(List.of(),
                NetdataAttach.parseEnvironment("JDK_JAVA_OPTIONS=-Xmx1g\0"), null)));
    }

    private static void testHeaps() {
        long mib = 1 << 20;
        require(NetdataAttach.maximumHeap(List.of(), 4096 * mib) == 1024 * mib);
        require(NetdataAttach.maximumHeap(List.of(), 256 * mib) == 124 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAMPercentage=12.5"), 4096 * mib) == 512 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xms512m"), 4096 * mib) == 1024 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xms2g"), 4096 * mib) == 2048 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xms384m", "-ms512m"), 1024 * mib) == 512 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:InitialHeapSize=2g"), 4096 * mib) == 2048 * mib);
        // What Java 21 chooses with these options.
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAMFraction=2"), 4096 * mib) == 2048 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAMPercentage=10", "-XX:MaxRAMFraction=2"), 5120 * mib)
                == 512 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAMPercentage=0"), 4096 * mib) == 124 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAM=1g"), 4096 * mib) == 256 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAM=4g", "-XX:MaxRAMFraction=2"), 1024 * mib) == 2048 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAM=1g", "-Xms512m"), 4096 * mib) == 512 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAM=1g", "-Xmx300m"), 4096 * mib) == 300 * mib);
        // Java takes the last value, whatever its spelling.
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxHeapSize=1G", "-XX:MaxRAMPercentage=50", "-Xmx64m"), 0)
                == 64 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xmx64m", "-XX:MaxHeapSize=65536k"), 0) == 64 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xmx67108864"), 0) == 64 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xmx256m", "-mx64m"), 1024 * mib) == 64 * mib);
        require(NetdataAttach.maximumHeap(List.of("-mx64m", "-Xmx256m"), 1024 * mib) == 256 * mib);

        String smaps = """
                e0000000-e8000000 rw-p 00000000 00:00 0
                Size:             131072 kB
                Rss:               65536 kB
                e8000000-f0000000 ---p 00000000 00:00 0
                Rss:                1024 kB
                f0000000-f8000000 rw-p 00000000 00:00 0
                Rss:               98304 kB
                ffffffffff600000-ffffffffff601000 --xp 00000000 00:00 0 [vsyscall]
                Rss:                   4 kB
                """;
        String g1 = " garbage-first heap   total 1K, used 1K [0x00000000e0000000, 0x00000000f4000000)\n";
        String parallel = " PSYoungGen total 1K, used 1K [0x00000000e8000000, 0x0, 0x0)\n"
                + " ParOldGen total 1K, used 1K [0x00000000e0000000, 0x1, 0x1)\n";
        for (String info : new String[]{g1, parallel}) {
            // 64 MiB of the last mapping are not heap, so only 32 of its 96 MiB are certain.
            require(NetdataAttach.residentHeap(info, smaps.lines(), 320 * mib) == (64 + 1 + 32) * mib);
            require(NetdataAttach.residentHeap(info, smaps.lines(), 384 * mib) == (64 + 1 + 96) * mib);
            require(NetdataAttach.residentHeap(info, smaps.lines(), 128 * mib) == 64 * mib);
        }
        for (String info : new String[]{"", " ZHeap used 40M, capacity 256M, max capacity 4096M\n"}) {
            require(NetdataAttach.residentHeap(info, smaps.lines(), 384 * mib) == 0);
        }
    }

    private static void testMemoryAnswers() throws IOException {
        Path proc = Files.createTempDirectory("netdata-attach");
        Path process = Files.createDirectory(proc.resolve("7"));
        Path cgroups = Files.createDirectories(proc.resolve("cgroups"));
        List<Path> files = List.of(process.resolve("cmdline"), process.resolve("cgroup"), proc.resolve("meminfo"),
                cgroups.resolve("cgroup.controllers"), cgroups.resolve("shop/cgroup.controllers"));
        Files.createDirectory(cgroups.resolve("shop"));
        List<String> contents = List.of("java\0-Xmx64m\0-jar\0a.jar\0", "0::/shop\n",
                "MemTotal: 2097152 kB\nMemAvailable: 2097152 kB\n", "", "");
        try {
            for (int i = 0; i < files.size(); i++) Files.writeString(files.get(i), contents.get(i));
            var memory = new Memory(proc, "7", cgroups);
            for (boolean running : new boolean[]{false, true}) {
                Files.writeString(files.get(1), contents.get(1));
                Files.writeString(files.get(2), contents.get(2));
                require(NetdataAttach.examineMemory(process, memory, running).equals("READY"));
                // Only the launcher needs to see the group. A load works in the root group, too.
                Files.writeString(files.get(1), "0::/\n");
                require(NetdataAttach.examineMemory(process, memory, running).equals(running ? "READY" : "CGROUP"));
                Files.writeString(files.get(2), "MemTotal: 2097152 kB\nMemAvailable: 1024 kB\n");
                Files.writeString(files.get(1), contents.get(1));
                require(NetdataAttach.examineMemory(process, memory, running).startsWith("H"));
                // The answer names what cannot be read.
                Files.writeString(files.get(2), "");
                require(NetdataAttach.examineMemory(process, memory, running).equals("MEMINFO"));
                Files.writeString(files.get(1), "");
                require(NetdataAttach.examineMemory(process, memory, running).equals("CGROUP"));
            }
        } finally {
            for (Path file : files) Files.deleteIfExists(file);
            for (Path directory : List.of(cgroups.resolve("shop"), cgroups, process, proc)) Files.delete(directory);
        }
    }

    private static void testJVMs() {
        Properties system = new Properties();
        system.setProperty("java.vm.name", "OpenJDK 64-Bit Server VM");
        system.setProperty("os.arch", "amd64");
        require(!Eligibility.supportedJVM(system));
        for (String vendor : new String[]{"Eclipse Adoptium", "Amazon.com Inc.", "Debian", "Other"}) {
            system.setProperty("java.vendor", vendor);
            for (String major : new String[]{"11", "17", "21", "24", "25", "26"}) {
                system.setProperty("java.specification.version", major);
                boolean supported = switch (major) {
                    case "17", "25" -> vendor.equals("Eclipse Adoptium") || vendor.equals("Amazon.com Inc.");
                    case "21" -> !vendor.equals("Other");
                    default -> false;
                };
                require(Eligibility.supportedJVM(system) == supported);
            }
        }
        system.setProperty("java.vendor", "Eclipse Adoptium");
        system.setProperty("java.specification.version", "21");
        system.setProperty("os.arch", "aarch64");
        require(!Eligibility.supportedJVM(system));
        system.setProperty("os.arch", "amd64");
        system.setProperty("java.vm.name", "Eclipse OpenJ9 VM");
        require(!Eligibility.supportedJVM(system));
    }

    public static void main(String[] args) throws Exception {
        String config = "/usr/share/netdata/java/opentelemetry-javaagent.properties";
        String options = NetdataAttach.agentOptions("/opt/java/opentelemetry-javaagent.jar", config);
        require(options.equals("otel.javaagent.configuration-file=" + config));
        NetdataAttach.agentOptions("a".repeat(1023 - options.length()), config);
        try {
            NetdataAttach.agentOptions("a".repeat(1024 - options.length()), config);
            throw new AssertionError("Oversized attach argument accepted");
        } catch (IllegalArgumentException expected) {
            // Exactly one byte over the HotSpot limit.
        }
        testConfiguration();
        testRuntimes();
        testLaunches();
        testHeaps();
        testMemoryAnswers();
        testJVMs();
        testApplications();
        System.out.println("Java launch, configuration and application checks passed");
    }
}
