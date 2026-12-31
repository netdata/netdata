// SPDX-License-Identifier: GPL-3.0-or-later

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Properties;
import java.util.jar.Attributes;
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

    private static void requireAnswer(String expected, String answer) {
        if (!Objects.equals(expected, answer)) throw new AssertionError("expected " + expected + ", got " + answer);
    }

    /** The versions are those of Spring Boot, Spring MVC, Tomcat and HikariCP. */
    private static void testArchive(String expected, String versions, String... extra) throws Exception {
        testArchive(expected, Map.of(), versions, extra);
    }

    private static void testArchive(String expected, Map<String, String> changes, String versions, String... extra)
            throws Exception {
        String[] version = versions.split(" ");
        var libraries = new ArrayList<>(List.of("spring-boot-" + version[0], "spring-boot-autoconfigure-" + version[0],
                "spring-webmvc-" + version[1], "tomcat-embed-core-" + version[2], "HikariCP-" + version[3]));
        for (String library : extra) {
            // A minus takes a library away.
            if (library.startsWith("-")) require(libraries.remove(library.substring(1)));
            else libraries.add(library);
        }
        Path file = Files.createTempFile("netdata-attach", ".jar");
        try {
            var manifest = new Manifest();
            var attributes = manifest.getMainAttributes();
            attributes.putValue("Manifest-Version", "1.0");
            attributes.putValue("Main-Class", "org.springframework.boot.loader.launch.JarLauncher");
            attributes.putValue("Spring-Boot-Version", version[0]);
            changes.forEach((name, value) -> {
                if (value.isEmpty()) attributes.remove(new Attributes.Name(name));
                else attributes.putValue(name, value);
            });
            try (var jar = new JarOutputStream(Files.newOutputStream(file), manifest)) {
                for (String library : libraries) {
                    jar.putNextEntry(new JarEntry("BOOT-INF/lib/" + library + ".jar"));
                    jar.closeEntry();
                }
            }
            requireAnswer(expected, Eligibility.refuseJar(file));
        } finally {
            Files.delete(file);
        }
    }

    private static void testApplications() throws Exception {
        // The tested versions, then later patch releases of the same lines.
        for (String versions : List.of("3.2.11 6.1.14 10.1.31 5.0.1", "3.3.12 6.1.20 10.1.41 5.1.0",
                "3.4.11 6.2.12 10.1.48 5.1.0", "3.5.7 6.2.12 10.1.48 6.3.3", "4.0.1 7.0.2 11.0.15 7.0.2",
                "4.1.4 7.0.12 11.0.30 7.0.2", "4.2.1 7.1.1 11.0.30 7.1.0", "3.5.16 6.2.19 10.1.55 6.3.3",
                "3.5.7 6.2.100 10.1.48 6.3.10", "4.0.2 7.0.2 11.0.15 7.0.2", "3.5.999999 6.2.12 10.1.48 6.3.3")) {
            testArchive(null, versions);
        }

        testArchive("BOOT 3.5.6 3.5.7", "3.5.6 6.2.12 10.1.48 6.3.3");
        testArchive("MVC 6.2.11 6.2.12", "3.5.7 6.2.11 10.1.48 6.3.3");
        testArchive("TOMCAT 10.1.9 10.1.48", "3.5.7 6.2.12 10.1.9 6.3.3");
        testArchive("HIKARI 6.3.2 6.3.3", "3.5.7 6.2.12 10.1.48 6.3.2");
        // The lines belong together, even if both are supported with other versions of Spring Boot.
        testArchive("MVC 7.0.12 6.2.12", "3.5.7 7.0.12 10.1.48 6.3.3");
        testArchive("TOMCAT 11.0.30 10.1.48", "3.5.7 6.2.12 11.0.30 6.3.3");
        testArchive("HIKARI 7.0.2 6.3.3", "3.5.7 6.2.12 10.1.48 7.0.2");
        for (String line : List.of("2.7.18", "3.1.12", "3.6.0", "3.50.7", "4.3.0", "5.0.0", "3.5", "35.7.1")) {
            testArchive("BOOT " + line + " 3.2 4.2", line + " 6.2.12 10.1.48 6.3.3");
        }
        // Only plain releases.
        for (String boot : List.of("3.5.8-SNAPSHOT", "3.5.8-RC1", "3.5.8.1", "3.5.08", "3.5.", "3.5.1000000", "3.5.x")) {
            testArchive("BOOT " + boot + " 3.5.7", boot + " 6.2.12 10.1.48 6.3.3");
        }
        testArchive("TOMCAT 10.1.50-dev 10.1.48", "3.5.7 6.2.12 10.1.50-dev 6.3.3");
        // Nothing unusual of the application gets into the answer.
        testArchive("BOOT", "v3.5.7 6.2.12 10.1.48 6.3.3");
        testArchive("BOOT", "3.5.7;x 6.2.12 10.1.48 6.3.3");
        testArchive("BOOT", "3.5." + "1".repeat(40) + " 6.2.12 10.1.48 6.3.3");
        testArchive("HIKARI", "3.5.7 6.2.12 10.1.48 java7-2.4.13");

        for (String library : List.of("BOOT spring-boot-3.5.7", "MVC spring-webmvc-6.2.12",
                "TOMCAT tomcat-embed-core-10.1.48", "HIKARI HikariCP-6.3.3")) {
            String[] parts = library.split(" ");
            testArchive(parts[0] + " several", "3.5.8 6.2.14 10.1.49 6.3.4", parts[1]);
            testArchive(parts[0] + " none", "3.5.7 6.2.12 10.1.48 6.3.3", "-" + parts[1]);
        }
        // A launch that Netdata does not know, and an application that brings its own agent.
        var changes = Map.of("Main-Class", "org.example.Main", "Launcher-Agent-Class", "org.example.Agent",
                "Spring-Boot-Version", "");
        for (var change : changes.entrySet()) {
            testArchive("STACK", Map.ofEntries(change), "3.5.8 6.2.14 10.1.49 6.3.3");
        }
        // The version is what a user can change, so it comes before the launcher class of old versions.
        testArchive("BOOT 2.7.18 3.2 4.2", Map.of("Main-Class", "org.springframework.boot.loader.JarLauncher"),
                "2.7.18 5.3.31 9.0.83 4.0.3");
        requireAnswer("STACK", Eligibility.refuseJar(Path.of("/missing.jar")));
    }

    /** Both rules for options read these cases. Whatever contains "secret" is a value. */
    private static void testOptions() throws IOException {
        for (String line : Files.readAllLines(Path.of("src/collectors/java.plugin/tests/options.txt"))) {
            if (line.isEmpty() || line.startsWith("#")) continue;
            String[] parts = line.split(" \\| ", 2);
            String answer = Eligibility.refuseOptions(List.of("-Xmx1g", parts[1], "-Dx=y"), null, null);
            requireAnswer(parts[0].equals("ok") ? null : parts[0], answer);
        }
        requireAnswer(null, Eligibility.refuseOptions(List.of("--add-opens", "java.base/java.lang=ALL-UNNAMED"), null, null));
        requireAnswer("FLAG -", Eligibility.refuseOptions(List.of("--enable-preview", "x"), null, null));
        requireAnswer("OTHER a.jar", Eligibility.refuseOptions(List.of("-javaagent:a.jar", "-agentlib:jdwp"), null, null));
    }

    private static String refuse(String environment, Path launcher) throws Exception {
        return Eligibility.refuseVariables(NetdataAttach.parseEnvironment(environment), launcher);
    }

    private static void testConfiguration() throws Exception {
        require(refuse("", null) == null);
        require(refuse("PATH=/usr/bin\0EMPTY=\0", null) == null);
        for (String key : new String[]{"OTEL_METRICS_EXPORTER", "otel.javaagent.configuration-file"}) {
            requireAnswer("OTEL " + key, refuse("JDK_JAVA_OPTIONS=x\0ABC=1\0" + key + "=secret\0", null));
        }
        for (String key : new String[]{"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS"}) {
            requireAnswer("FLAG - " + key, refuse("JDK_JAVA_OPTIONS=x\0ABC=1\0" + key + "=secret\0", null));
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
        requireAnswer(null, Eligibility.refuseProperties(system));
        for (String key : new String[]{"otel.javaagent.configuration-file", "OTEL.EXPORTER.OTLP.HEADERS",
                "otel-instrumentation-common-default-enabled", "java.security.manager"}) {
            system.setProperty(key, "secret");
            requireAnswer(key.equals("java.security.manager") ? "MANAGER -" : "OTEL " + key,
                    Eligibility.refuseProperties(system));
            system.remove(key);
        }
        system.setProperty("java.security.manager", "disallow");
        requireAnswer(null, Eligibility.refuseProperties(system));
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

    }

    private static void testLaunches() throws Exception {
        var environment = NetdataAttach.parseEnvironment("PATH=/usr/bin\0");
        requireAnswer(null, NetdataAttach.refuseConfiguration(List.of("-Xmx1g", "-Xshare:auto", "-Xshare:off",
                "-XX:SharedArchiveFile=a.jsa", "-XX:-AutoCreateSharedArchive",
                "-Dx=-XX:ArchiveClassesAtExit=a.jsa", "-Dy", "-Djava.security.manager=disallow"), environment, null));
        for (String option : new String[]{"-Xshare:dump", "-Xshare:on", "-XX:ArchiveClassesAtExit=a.jsa",
                "-XX:+AutoCreateSharedArchive", "-XX:+RecordDynamicDumpInfo", "-XX:+DumpSharedSpaces",
                "-XX:+DynamicDumpSharedSpaces", "-XX:VMOptionsFile=a", "-XX:Flags=a", "-XX:AOTMode=on",
                "-XX:AOTCacheOutput=a.aot", "-XX:+AOTClassLinking"}) {
            requireAnswer("ARCHIVE " + option.split("=")[0],
                    NetdataAttach.refuseConfiguration(List.of(option, "-Xmx1g"), environment, null));
        }
        requireAnswer("OTEL otel.x", NetdataAttach.refuseConfiguration(List.of("-Dotel.x=y"), environment, null));
        requireAnswer("OPTIONS", NetdataAttach.refuseConfiguration(List.of(),
                NetdataAttach.parseEnvironment("JDK_JAVA_OPTIONS=-Xmx1g\0"), null));
    }

    /** What procfs shows of a process. */
    private static void testProcesses() throws Exception {
        Path proc = Files.createTempDirectory("netdata-attach").toRealPath();
        Path home = proc.resolve("root/jdk");
        Path jar = proc.resolve("root/srv/orders.jar");
        try {
            Files.createDirectories(home.resolve("lib"));
            Files.createDirectories(jar.getParent());
            Files.createDirectory(proc.resolve("fd"));
            Files.createSymbolicLink(proc.resolve("exe"), Path.of("/jdk/bin/java"));
            Files.writeString(proc.resolve("cmdline"), "java\0-Xmx64m\0-jar\0/srv/orders.jar\0");
            Files.writeString(proc.resolve("environ"), "PATH=/usr/bin\0");
            Files.writeString(proc.resolve("maps"), "7f00 r-xp 00000000 08:01 1 /jdk/lib/server/libjvm.so\n");
            // The application comes first, then the runtime, then its configuration.
            for (Path launcher : new Path[]{Path.of("/launcher.jar"), null}) {
                requireAnswer("STACK", NetdataAttach.examine(proc, launcher));
            }
            Files.writeString(jar, "");
            Files.createSymbolicLink(proc.resolve("fd/4"), jar);
            writeApplication(jar, "3.5.6");
            requireAnswer("BOOT 3.5.6 3.5.7", NetdataAttach.examine(proc, null));
            writeApplication(jar, "3.5.7");
            requireAnswer("JDK", NetdataAttach.examine(proc, Path.of("/launcher.jar")));
            requireAnswer("INSTRUMENT", NetdataAttach.examine(proc, null)); // A load asks the JVM for its version.
            Files.writeString(home.resolve("release"), "JAVA_VERSION=\"24.0.2\"\n");
            requireAnswer("JDK", NetdataAttach.examine(proc, null));
            Files.writeString(home.resolve("release"), "JAVA_VERSION=\"21.0.9\"\n");
            requireAnswer("INSTRUMENT", NetdataAttach.examine(proc, null));
            Files.writeString(home.resolve("lib/libinstrument.so"), "");
            requireAnswer("READY", NetdataAttach.examine(proc, null));
            // An agent that no option shows.
            Files.writeString(proc.resolve("maps"), "7f00 r-xp 00000000 08:01 1 /jdk/lib/libinstrument.so\n");
            requireAnswer("OTHER -", NetdataAttach.examine(proc, null));
            Files.writeString(proc.resolve("maps"), "7f00 r-xp 00000000 08:01 1 /jdk/lib/libjdwp.so\n");
            requireAnswer("DEBUG -", NetdataAttach.examine(proc, null));
            Files.writeString(proc.resolve("environ"), "OTEL_SERVICE_NAME=secret\0");
            requireAnswer("OTEL OTEL_SERVICE_NAME", NetdataAttach.examine(proc, null));
        } finally {
            try (var files = Files.walk(proc)) {
                files.sorted(Comparator.reverseOrder()).forEach(file -> file.toFile().delete());
            }
        }
    }

    /** Overwrites the file, because an open file of a process stays the same. */
    private static void writeApplication(Path file, String boot) throws IOException {
        var manifest = new Manifest();
        manifest.getMainAttributes().putValue("Manifest-Version", "1.0");
        manifest.getMainAttributes().putValue("Main-Class", "org.springframework.boot.loader.launch.JarLauncher");
        manifest.getMainAttributes().putValue("Spring-Boot-Version", boot);
        try (var jar = new JarOutputStream(Files.newOutputStream(file), manifest)) {
            for (String library : List.of("spring-boot-" + boot, "spring-webmvc-6.2.12", "tomcat-embed-core-10.1.48",
                    "HikariCP-6.3.3")) {
                jar.putNextEntry(new JarEntry("BOOT-INF/lib/" + library + ".jar"));
                jar.closeEntry();
            }
        }
    }

    private static void testHeaps() {
        long mib = 1 << 20;
        require(NetdataAttach.maximumHeap(List.of(), 4096 * mib) == 1024 * mib);
        require(NetdataAttach.maximumHeap(List.of(), 256 * mib) == 124 * mib);
        require(NetdataAttach.maximumHeap(List.of("-XX:MaxRAMPercentage=12.5"), 4096 * mib) == 512 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xms512m"), 4096 * mib) == 1024 * mib);
        require(NetdataAttach.maximumHeap(List.of("-Xms2g"), 4096 * mib) == 2048 * mib);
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
        testOptions();
        testProcesses();
        testHeaps();
        testMemoryAnswers();
        testJVMs();
        testApplications();
        System.out.println("Java launch, configuration and application checks passed");
    }
}
