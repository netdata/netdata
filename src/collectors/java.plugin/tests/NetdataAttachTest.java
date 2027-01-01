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
        requireAnswer("FLAG -", Eligibility.refuseOptions(List.of("-\u202esecret"), null, null));
        // A low limit counts, also when a later one replaces it.
        requireAnswer("CLASSES -XX:MaxMetaspaceSize", Eligibility.refuseOptions(
                List.of("-XX:MaxMetaspaceSize=1g", "-XX:MaxMetaspaceSize=64m", "-XX:MaxMetaspaceSize=1g"), null, null));
        requireAnswer("OTHER a.jar", Eligibility.refuseOptions(List.of("-javaagent:a.jar", "-agentlib:jdwp"), null, null));
    }

    /** Checks an environment and a command line without options in front of -jar. */
    private static String refuse(String environment, Path launcher, NetdataAttach.Question question, String... options) throws Exception {
        var variables = NetdataAttach.parseEnvironment(environment);
        return NetdataAttach.refuseConfiguration(
                NetdataAttach.sources(List.of(options), variables), variables, launcher, question);
    }

    private static void testConfiguration() throws Exception {
        Path launcher = Files.createTempFile("netdata-java-start", ".jar");
        try {
            Path link = launcher.resolveSibling(launcher.getFileName() + ".link");
            Files.createSymbolicLink(link, launcher);
            try {
                testEnvironments(launcher, link);
            } finally {
                Files.delete(link);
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

    private static void testEnvironments(Path launcher, Path link) throws Exception {
        String own = "JDK_JAVA_OPTIONS=-javaagent:";
        for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
            for (String harmless : new String[]{"", "PATH=/usr/bin\0EMPTY=\0", own + launcher + "\0", own + link + "\0",
                    "JAVA_TOOL_OPTIONS=\0", "JAVA_TOOL_OPTIONS=-Xmx1g -Dfile.encoding=UTF-8\0_JAVA_OPTIONS=-Dx='a b'\0",
                    "_JAVA_OPTIONS=-XX:MaxMetaspaceSize=256m -XX:CompressedClassSpaceSize=64m\0",
                    "JAVA_TOOL_OPTIONS=-XX:+ExitOnOutOfMemoryError --add-opens=java.base/java.lang=ALL-UNNAMED\0"}) {
                requireAnswer(null, refuse(harmless, launcher, question));
            }
            for (String key : new String[]{"OTEL_METRICS_EXPORTER", "otel.javaagent.configuration-file"}) {
                requireAnswer("OTEL " + key, refuse("ABC=1\0" + key + "=secret\0", launcher, question));
            }
            for (String key : new String[]{"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS"}) {
                Map<String, String> refused = Map.of(
                        "-javaagent:/opt/dd-java-agent.jar=secret -Xmx1g", "OTHER dd-java-agent.jar ",
                        "-Xmx1g '-javaagent:/opt/a b/agent.jar'", "OTHER agent.jar ",
                        "-java\"agent:/opt/x.jar\"", "OTHER x.jar ",
                        "-Dx=y\n-agentlib:jdwp=address=secret", "DEBUG - ",
                        "-Dotel.service.name=secret", "OTEL otel.service.name ",
                        "-Djava.security.manager", "MANAGER - ",
                        "@secret", "FLAG - ",
                        "-Xmx1g -Dx='secret", "FLAG - ",
                        "-XX:ArchiveClassesAtExit=secret", "ARCHIVE -XX:ArchiveClassesAtExit ",
                        "-Xshare:dump", "ARCHIVE -Xshare:dump ");
                for (var value : refused.entrySet()) {
                    requireAnswer(value.getValue() + key,
                            refuse(key + "=" + value.getKey() + "\0", launcher, question, "-Dserver.port=1"));
                }
                requireAnswer("CLASSES -XX:MaxMetaspaceSize " + key,
                        refuse(key + "=-XX:MaxMetaspaceSize=255m\0", launcher, question, "-XX:MaxMetaspaceSize=1g"));
                // One value of two can be hidden behind the other.
                requireAnswer("FLAG - " + key, refuse(key + "=-Dx=y\0" + key + "=-Dx=y\0", launcher, question));
            }
            // Another variable is none of the JVM.
            requireAnswer(null, refuse("JAVA_OPTS=-javaagent:x.jar\0MY_JAVA_TOOL_OPTIONS=x\0", launcher, question));
        }

        // The launch option replaces the variable, so the application would lose what is there.
        for (String value : new String[]{"", "-Xmx1g", "-javaagent:" + launcher + " -Xmx1g"}) {
            requireAnswer("OPTIONS", refuse("JDK_JAVA_OPTIONS=" + value + "\0", launcher, NetdataAttach.Question.START));
            requireAnswer(null, refuse("JDK_JAVA_OPTIONS=" + value + "\0", launcher, NetdataAttach.Question.LOAD));
        }
        for (String agent : new String[]{"/missing.jar", launcher + "=x"}) {
            String name = agent.substring(agent.lastIndexOf('/') + 1).replace("=x", "");
            requireAnswer("OTHER " + name + " JDK_JAVA_OPTIONS", refuse(own + agent + "\0", launcher, NetdataAttach.Question.START));
        }

        // They rule out a load into the running JVM, but not a start with the agent.
        for (String option : new String[]{"-XX:+DisableAttachMechanism", "-XX:-EnableDynamicAgentLoading"}) {
            requireAnswer(null, refuse("JAVA_TOOL_OPTIONS=" + option + "\0", launcher, NetdataAttach.Question.START));
            requireAnswer("ATTACH " + option + " JAVA_TOOL_OPTIONS",
                    refuse("JAVA_TOOL_OPTIONS=" + option + "\0", launcher, NetdataAttach.Question.LOAD));
        }
    }

    /** What Java 17, 21 and 25 make of these values. */
    private static void testSplit() {
        var expected = Map.ofEntries(
                Map.entry("", List.of()),
                Map.entry(" \t ", List.of()),
                Map.entry("-Xmx1g", List.of("-Xmx1g")),
                Map.entry("  -Da=1\t-Db=2\n-Dc=3\u000b-Dd=4\f-De=5\r-Df=6 ",
                        List.of("-Da=1", "-Db=2", "-Dc=3", "-Dd=4", "-De=5", "-Df=6")),
                Map.entry("-Da=1\u00a0-Db=2", List.of("-Da=1\u00a0-Db=2")),
                Map.entry("-Da='x y' \"-Db=1 2\"", List.of("-Da=x y", "-Db=1 2")),
                Map.entry("-Da='it is \"x\"'", List.of("-Da=it is \"x\"")),
                Map.entry("'-Xm'x\"64m\"", List.of("-Xmx64m")),
                Map.entry("-Da=\\' -Xmx1g'", List.of("-Da=\\ -Xmx1g")),
                Map.entry("-Da=1 ''", List.of("-Da=1", "")),
                Map.entry("-Da='1 2", List.of("-Da=1 2", "")),
                Map.entry("-Da=1 '", List.of("-Da=1", "", "")));
        for (var value : expected.entrySet()) {
            require(NetdataAttach.split(value.getKey()).equals(value.getValue()));
        }
    }

    /** The JVM takes the last value: JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS, the command line, _JAVA_OPTIONS. */
    private static void testOrder() throws Exception {
        long mib = 1 << 20;
        String tool = "JAVA_TOOL_OPTIONS=-Xmx1g\0";
        String jdk = "JDK_JAVA_OPTIONS=-Xmx2g\0";
        String last = "_JAVA_OPTIONS=-XX:MaxHeapSize=3g\0";
        var heaps = Map.of(tool, 1024L, tool + jdk, 2048L, jdk + tool, 2048L, last + tool + jdk, 3072L, "", 256L);
        for (var heap : heaps.entrySet()) {
            var environment = NetdataAttach.parseEnvironment(heap.getKey());
            require(NetdataAttach.maximumHeap(
                    NetdataAttach.options(NetdataAttach.sources(List.of(), environment)), 1024 * mib) == heap.getValue() * mib);
            // The command line comes after two of them.
            long expected = heap.getKey().contains(last) ? 3072 : 64;
            require(NetdataAttach.maximumHeap(
                    NetdataAttach.options(NetdataAttach.sources(List.of("-Xmx64m"), environment)), 0) == expected * mib);
        }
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

    private static void testArchives() throws Exception {
        Path launcher = Path.of("/launcher.jar");
        requireAnswer(null, refuse("", launcher, NetdataAttach.Question.START, "-Xmx1g", "-Xshare:auto", "-Xshare:off",
                "-XX:SharedArchiveFile=a.jsa", "-XX:-AutoCreateSharedArchive", "-Dx=-XX:ArchiveClassesAtExit=a.jsa"));
        for (String option : new String[]{"-Xshare:dump", "-Xshare:on", "-XX:ArchiveClassesAtExit=a.jsa",
                "-XX:+AutoCreateSharedArchive", "-XX:+RecordDynamicDumpInfo", "-XX:+DumpSharedSpaces",
                "-XX:+DynamicDumpSharedSpaces", "-XX:VMOptionsFile=a", "-XX:Flags=a", "-XX:AOTMode=on",
                "-XX:AOTCacheOutput=a.aot", "-XX:+AOTClassLinking"}) {
            for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
                requireAnswer("ARCHIVE " + option.split("=")[0], refuse("", launcher, question, option, "-Xmx1g"));
            }
        }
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
            Path launcher = Files.writeString(proc.resolve("netdata-java-start.jar"), "");
            requireAnswer("STACK", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.START));
            requireAnswer("STACK", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
            Files.writeString(jar, "");
            Files.createSymbolicLink(proc.resolve("fd/4"), jar);
            writeApplication(jar, "3.5.6");
            requireAnswer("BOOT 3.5.6 3.5.7", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
            writeApplication(jar, "3.5.7");
            requireAnswer("JDK", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.START));
            requireAnswer("INSTRUMENT", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD)); // A load asks the JVM for its version.
            Files.writeString(home.resolve("release"), "JAVA_VERSION=\"24.0.2\"\n");
            requireAnswer("JDK", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
            Files.writeString(home.resolve("release"), "JAVA_VERSION=\"21.0.9\"\n");
            requireAnswer("INSTRUMENT", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
            Files.writeString(home.resolve("lib/libinstrument.so"), "");
            for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
                requireAnswer("READY", NetdataAttach.examine(proc, launcher, question));
                Files.writeString(proc.resolve("environ"), "JAVA_TOOL_OPTIONS=-javaagent:/opt/dd-java-agent.jar\0");
                requireAnswer("OTHER dd-java-agent.jar JAVA_TOOL_OPTIONS", NetdataAttach.examine(proc, launcher, question));
                Files.writeString(proc.resolve("environ"), "JDK_JAVA_OPTIONS=-javaagent:" + launcher + "\0");
                requireAnswer(question == NetdataAttach.Question.RESTART ? "READY" : "PRESENT",
                        NetdataAttach.examine(proc, launcher, question));
                Files.writeString(proc.resolve("environ"), "PATH=/usr/bin\0");
            }
            // An agent that no option shows.
            Files.writeString(proc.resolve("maps"), "7f00 r-xp 00000000 08:01 1 /jdk/lib/libinstrument.so\n");
            requireAnswer("OTHER -", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
            requireAnswer("OTHER -", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.START));
            // After a load, that is the agent of Netdata.
            requireAnswer("READY", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.RESTART));
            Files.writeString(proc.resolve("maps"), "7f00 r-xp 00000000 08:01 1 /jdk/lib/libjdwp.so\n");
            for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
                requireAnswer("DEBUG -", NetdataAttach.examine(proc, launcher, question));
            }
            Files.writeString(proc.resolve("environ"), "OTEL_SERVICE_NAME=secret\0");
            requireAnswer("OTEL OTEL_SERVICE_NAME", NetdataAttach.examine(proc, launcher, NetdataAttach.Question.LOAD));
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
                process.resolve("environ"),
                cgroups.resolve("cgroup.controllers"), cgroups.resolve("shop/cgroup.controllers"));
        Files.createDirectory(cgroups.resolve("shop"));
        List<String> contents = List.of("java\0-Xmx64m\0-jar\0a.jar\0", "0::/shop\n",
                "MemTotal: 2097152 kB\nMemAvailable: 2097152 kB\n", "", "", "");
        try {
            for (int i = 0; i < files.size(); i++) Files.writeString(files.get(i), contents.get(i));
            var memory = new Memory(proc, "7", cgroups);
            for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
                Files.writeString(files.get(1), contents.get(1));
                Files.writeString(files.get(2), contents.get(2));
                require(NetdataAttach.examineMemory(process, memory, question).equals("READY"));
                // Only the launcher needs to see the group. A load works in the root group, too.
                Files.writeString(files.get(1), "0::/\n");
                require(NetdataAttach.examineMemory(process, memory, question).equals(question == NetdataAttach.Question.LOAD ? "READY" : "CGROUP"));
                Files.writeString(files.get(2), "MemTotal: 2097152 kB\nMemAvailable: 1024 kB\n");
                Files.writeString(files.get(1), contents.get(1));
                require(NetdataAttach.examineMemory(process, memory, question).startsWith("H"));
                // The answer names what cannot be read.
                Files.writeString(files.get(2), "");
                require(NetdataAttach.examineMemory(process, memory, question).equals("MEMINFO"));
                Files.writeString(files.get(1), "");
                require(NetdataAttach.examineMemory(process, memory, question).equals("CGROUP"));
            }

            // A heap from a variable counts below a limit, and only the last value does. A missed one could get the
            // application killed.
            Files.writeString(files.get(1), contents.get(1));
            Files.writeString(files.get(2), contents.get(2));
            Files.writeString(process.resolve("smaps_rollup"), "Pss_Anon: 102400 kB\nPss_Shmem: 0 kB\n");
            for (var limit : Map.of("max", "1073741824\n", "high", "max\n", "current", "0\n", "stat", "inactive_file 0\n")
                    .entrySet()) {
                Files.writeString(cgroups.resolve("shop/memory." + limit.getKey()), limit.getValue());
            }
            for (NetdataAttach.Question question : NetdataAttach.Question.values()) {
                for (var heap : Map.of("", "READY", "JAVA_TOOL_OPTIONS=-Xmx900m\0", "READY",
                        "_JAVA_OPTIONS=-Xmx900m\0", "M", "_JAVA_OPTIONS='-Xmx900m' -Xmx64m\0", "READY",
                        "_JAVA_OPTIONS=-Xmx64m -XX:MaxHeapSize=900m\0", "M").entrySet()) {
                    Files.writeString(process.resolve("environ"), heap.getKey());
                    require(NetdataAttach.examineMemory(process, memory, question).startsWith(heap.getValue()));
                }
                Files.writeString(files.get(0), "java\0-jar\0a.jar\0");
                Files.writeString(process.resolve("environ"), "JAVA_TOOL_OPTIONS=-Xmx900m\0");
                require(NetdataAttach.examineMemory(process, memory, question).startsWith("M"));
                Files.writeString(files.get(0), contents.get(0));
            }
        } finally {
            Files.deleteIfExists(process.resolve("smaps_rollup"));
            for (String limit : List.of("max", "high", "current", "stat")) {
                Files.deleteIfExists(cgroups.resolve("shop/memory." + limit));
            }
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
        testSplit();
        testOrder();
        testArchives();
        testOptions();
        testProcesses();
        testHeaps();
        testMemoryAnswers();
        testJVMs();
        testApplications();
        System.out.println("Java launch, configuration and application checks passed");
    }
}
