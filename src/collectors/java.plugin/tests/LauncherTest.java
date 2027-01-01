// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.start;

import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.FileSystems;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.StandardOpenOption;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.jar.JarFile;
import java.util.stream.Stream;
import java.util.zip.ZipEntry;
import java.util.zip.ZipOutputStream;
import javax.tools.ToolProvider;

/**
 * Starts JVMs with the launch option. An application and an agent of the test stand in for the real
 * ones. Whatever is wrong, the application must start and see no output of the launcher.
 */
public final class LauncherTest {
    private static final String AGENT = "opentelemetry-javaagent.jar";
    private static final String EXTENSION = "netdata-javaagent-extension.jar";
    private static final String SETTINGS = "opentelemetry-javaagent.properties";
    private static final String LAUNCHER = "netdata-java-start.jar";

    private static final String JAVA = System.getProperty("java.home") + "/bin/java";
    private static final String STARTED = "application started, settings of the test, netdata-agent\n";
    private static final String IGNORED = "application started\n";

    /** Says which agent the application got and which threads anybody can see in /proc. */
    private static final String APPLICATION = """
            package org.springframework.boot.loader.launch;
            import java.nio.file.*;
            import java.util.TreeSet;
            public final class JarLauncher {
                public static void main(String[] args) throws Exception {
                    StringBuilder line = new StringBuilder("application started");
                    String settings = System.getProperty("test.settings");
                    if (settings != null) line.append(", ").append(settings);
                    // A new thread writes its name into /proc itself, after start() has returned.
                    long end = System.nanoTime() + 10_000_000_000L;
                    var names = names();
                    while (!names.containsAll(started()) && System.nanoTime() < end) {
                        Thread.sleep(5);
                        names = names();
                    }
                    for (String name : names) line.append(", ").append(name);
                    if (System.getProperty("test.other") != null) line.append(", other agent");
                    System.out.println(line);
                    if (args.length > 0) System.exit(new ProcessBuilder(args).inheritIO().start().waitFor());
                }

                private static TreeSet<String> started() {
                    var names = new TreeSet<String>();
                    for (Thread thread : Thread.getAllStackTraces().keySet()) {
                        if (thread.getName().startsWith("netdata-")) names.add(thread.getName());
                    }
                    return names;
                }

                private static TreeSet<String> names() throws java.io.IOException {
                    var names = new TreeSet<String>();
                    try (var tasks = Files.newDirectoryStream(Path.of("/proc/self/task"))) {
                        for (Path task : tasks) {
                            try {
                                String name = Files.readString(task.resolve("comm")).trim();
                                if (name.startsWith("netdata-")) names.add(name);
                            } catch (java.io.IOException e) {
                                // The thread has ended.
                            }
                        }
                    }
                    return names;
                }
            }
            """;

    /** Does what the settings say. */
    private static final String TEST_AGENT = """
            package io.opentelemetry.javaagent;
            import java.lang.instrument.Instrumentation;
            import java.nio.file.*;
            public final class OpenTelemetryAgent {
                public static void premain(String options, Instrumentation instrumentation) throws Exception {
                    if (!instrumentation.isRetransformClassesSupported()
                            || !instrumentation.isRedefineClassesSupported()) throw new IllegalStateException();
                    String mode = System.getProperty("test.agent", "");
                    if (mode.equals("throws")) throw new StackOverflowError();
                    if (mode.equals("silent")) return;
                    if (mode.equals("uninstall")) Files.delete(Path.of(System.getProperty("test.bundle"), "%s"));
                    String file = options.substring("otel.javaagent.configuration-file=".length());
                    // Two agents would leave the settings twice.
                    String previous = System.getProperty("test.settings", "");
                    System.setProperty("test.settings", previous + Files.readString(Path.of(file)));
                    Thread thread = new Thread(() -> {
                        try { Thread.sleep(Long.MAX_VALUE); } catch (InterruptedException e) { }
                    }, "netdata-agent");
                    thread.setDaemon(true);
                    thread.start();
                }
            }
            """.formatted(SETTINGS);

    /** Can pretend to run on another Java version. */
    private static final String OTHER_AGENT = """
            public final class OtherAgent {
                public static void premain(String version) {
                    System.setProperty("test.other", "true");
                    if (version != null) System.setProperty("java.specification.version", version);
                }
            }
            """;

    private interface Damage {
        void apply(Path bundle) throws IOException;
    }

    private record Case(String name, String output, Damage damage, Map<String, String> environment,
                        String... command) {}

    private final Path root;
    private final Path classes;
    private final List<Case> cases = new ArrayList<>();

    private LauncherTest(Path root) throws IOException {
        this.root = root;
        classes = Files.createDirectory(root.resolve("classes"));
        Path source = Files.createDirectory(root.resolve("source"));
        List<String> arguments = new ArrayList<>(List.of("-d", classes.toString()));
        for (var file : Map.of("JarLauncher", APPLICATION, "OpenTelemetryAgent", TEST_AGENT, "OtherAgent", OTHER_AGENT)
                .entrySet()) {
            arguments.add(Files.writeString(source.resolve(file.getKey() + ".java"), file.getValue()).toString());
        }
        require(ToolProvider.getSystemJavaCompiler().run(null, null, null, arguments.toArray(String[]::new)) == 0);
    }

    private static void require(boolean condition) {
        if (!condition) throw new AssertionError();
    }

    /** Writes a JAR from entries, which are empty, class files of the test or given contents. */
    private void jar(Path file, String manifest, Map<String, byte[]> entries) throws IOException {
        try (var jar = new ZipOutputStream(Files.newOutputStream(file))) {
            jar.putNextEntry(new ZipEntry(JarFile.MANIFEST_NAME));
            jar.write(manifest.getBytes(StandardCharsets.US_ASCII));
            for (var entry : entries.entrySet()) {
                jar.putNextEntry(new ZipEntry(entry.getKey()));
                jar.write(entry.getValue());
            }
        }
    }

    private void application(Path file, String boot) throws IOException {
        String name = "org/springframework/boot/loader/launch/JarLauncher.class";
        jar(file, "Main-Class: org.springframework.boot.loader.launch.JarLauncher\nSpring-Boot-Version: " + boot + "\n",
                Map.of(name, Files.readAllBytes(classes.resolve(name)),
                        "BOOT-INF/lib/spring-boot-3.5.7.jar", new byte[0],
                        "BOOT-INF/lib/spring-webmvc-6.2.12.jar", new byte[0],
                        "BOOT-INF/lib/tomcat-embed-core-10.1.48.jar", new byte[0],
                        "BOOT-INF/lib/HikariCP-6.3.3.jar", new byte[0]));
    }

    private static byte[] launcherEntry(String name) throws IOException {
        try (InputStream input = Launcher.class.getResourceAsStream(name)) {
            return input.readAllBytes();
        }
    }

    private void bundle(Path directory) throws IOException {
        Files.createDirectory(directory);
        String agent = "io/opentelemetry/javaagent/OpenTelemetryAgent.class";
        jar(directory.resolve(AGENT), "Premain-Class: io.opentelemetry.javaagent.OpenTelemetryAgent\n",
                Map.of(agent, Files.readAllBytes(classes.resolve(agent))));
        Files.writeString(directory.resolve(EXTENSION), "extension of the test");
        Files.writeString(directory.resolve(SETTINGS), "settings of the test");
        var list = new StringBuilder();
        for (String name : List.of(AGENT, EXTENSION, SETTINGS)) {
            list.append(Launcher.checksum(directory.resolve(name))).append(' ').append(name).append('\n');
        }
        jar(directory.resolve(LAUNCHER),
                Files.readString(Path.of("src/collectors/java.plugin/launcher/MANIFEST.MF")),
                Map.of("org/netdata/start/Launcher.class", launcherEntry("Launcher.class"),
                        "org/netdata/start/Launcher$1.class", launcherEntry("Launcher$1.class"),
                        "org/netdata/start/Eligibility.class", launcherEntry("Eligibility.class"),
                        "org/netdata/start/Memory.class", launcherEntry("Memory.class"),
                        "org/netdata/start/bundle", list.toString().getBytes(StandardCharsets.US_ASCII)));
    }

    private void add(String name, String output, Damage damage, Map<String, String> environment, String... command) {
        cases.add(new Case(name, output, damage, environment, command));
    }

    private void add(String name, String output, String... command) {
        add(name, output, bundle -> {}, Map.of(), command);
    }

    private static String refused(String reason) {
        return "application started, netdata-" + reason + "\n";
    }

    private static void truncate(Path file) throws IOException {
        try (var channel = Files.newByteChannel(file, StandardOpenOption.WRITE)) {
            channel.truncate(channel.size() / 2);
        }
    }

    private static void removeEntry(Path jar, String entry) throws IOException {
        try (var files = FileSystems.newFileSystem(jar)) {
            Files.delete(files.getPath(entry));
        }
    }

    private static void changeLastByte(Path file) throws IOException {
        byte[] data = Files.readAllBytes(file);
        data[data.length - 1]++;
        Files.write(file, data);
    }

    private void addCases() throws IOException {
        String app = root.resolve("app.jar").toString();
        String other = root.resolve("other.jar").toString();
        String otherAgent = "-javaagent:" + root.resolve("agent.jar");
        application(Path.of(app), "3.5.7");
        application(Path.of(other), "3.5.6");
        jar(root.resolve("agent.jar"), "Premain-Class: OtherAgent\n",
                Map.of("OtherAgent.class", Files.readAllBytes(classes.resolve("OtherAgent.class"))));

        add("supported application", STARTED, JAVA, "-jar", app);
        add("program that the application starts", STARTED + IGNORED, JAVA, "-jar", app, JAVA, "-cp", app,
                "org.springframework.boot.loader.launch.JarLauncher");
        add("no attachment allowed", STARTED, JAVA, "-XX:+DisableAttachMechanism",
                "-XX:-EnableDynamicAgentLoading", "-jar", app);
        add("option in both places", STARTED, JAVA, "LAUNCHER", "-jar", app);
        add("settings removed after the checks", STARTED, JAVA, "-Dtest.agent=uninstall",
                "-Dtest.bundle=BUNDLE", "-jar", app);

        // Launches that Netdata does not know leave no trace.
        String mainClass = "org.springframework.boot.loader.launch.JarLauncher";
        add("class path", IGNORED, JAVA, "-cp", app, mainClass);
        for (String version : List.of("1.8", "11", "24")) {
            add("Java " + version, "application started, other agent\n", bundle -> {}, Map.of("JDK_JAVA_OPTIONS", ""),
                    JAVA, otherAgent + "=" + version, "LAUNCHER", "-jar", app);
        }
        add("tool of the JDK", "jar " + System.getProperty("java.version") + "\n", bundle -> {},
                Map.of("JAVA_TOOL_OPTIONS", "LAUNCHER"), Path.of(JAVA).resolveSibling("jar").toString(), "--version");

        for (String name : List.of(AGENT, EXTENSION, SETTINGS)) {
            Map<String, Damage> damages = Map.of(
                    "missing ", bundle -> Files.delete(bundle.resolve(name)),
                    "truncated ", bundle -> truncate(bundle.resolve(name)),
                    "other version of ", bundle -> changeLastByte(bundle.resolve(name)));
            damages.forEach((kind, damage) ->
                    add(kind + name, refused("bundle"), damage, Map.of(), JAVA, "-jar", app));
            if (!System.getProperty("user.name").equals("root")) {
                add("unreadable " + name, refused("bundle"),
                        bundle -> Files.setPosixFilePermissions(bundle.resolve(name), Set.of()),
                        Map.of(), JAVA, "-jar", app);
            }
        }
        add("incomplete launcher", refused("failed"),
                bundle -> removeEntry(bundle.resolve(LAUNCHER), "org/netdata/start/Eligibility.class"),
                Map.of(), JAVA, "-jar", app);
        add("agent throws an error", refused("failed"), JAVA, "-Dtest.agent=throws", "-jar", app);
        add("agent does not start", refused("failed"), JAVA, "-Dtest.agent=silent", "-jar", app);

        add("other libraries", refused("boot"), JAVA, "-jar", other);
        // The application comes first. For an unsupported one, another Java would be in vain.
        add("other libraries and processor", refused("boot"), JAVA, "-Dos.arch=aarch64", "-jar", other);
        add("other processor", refused("jdk"), JAVA, "-Dos.arch=aarch64", "-jar", app);
        add("OpenTelemetry property", refused("otel"), JAVA, "-Dotel.service.name=x", "-jar", app);
        // Later versions do not start with a security manager.
        if (Runtime.version().feature() < 24) {
            add("security manager", refused("manager"), JAVA, "-Djava.security.manager=allow", "-jar", app);
        }
        add("debugger", refused("debug"), JAVA,
                "-agentlib:jdwp=transport=dt_socket,server=y,suspend=n,quiet=y,address=127.0.0.1:0", "-jar", app);
        add("enough memory for classes", STARTED, JAVA, "-XX:MaxMetaspaceSize=256m", "-XX:CompressedClassSpaceSize=64m",
                "-jar", app);
        // The JVM starts with all of them.
        for (String limit : List.of("MaxMetaspaceSize=255m", "MaxMetaspaceSize=0x10000000",
                "MaxMetaspaceSize=9223372036854775808", "CompressedClassSpaceSize=63m")) {
            add(limit, refused("classes"), JAVA, "-XX:" + limit, "-jar", app);
        }
        for (String variable : List.of("OTEL_SERVICE_NAME", "otel.service.name")) {
            add("variable " + variable, refused("otel"), bundle -> {}, Map.of(variable, "x"), JAVA, "-jar", app);
        }
        for (String variable : List.of("_JAVA_OPTIONS", "JAVA_TOOL_OPTIONS")) {
            add("harmless options in " + variable, STARTED, bundle -> {},
                    Map.of(variable, "-Dtest.variable='x y' -Xmx100m --add-opens=java.base/java.lang=ALL-UNNAMED"),
                    JAVA, "-jar", app);
            add("OpenTelemetry property in " + variable, refused("otel"), bundle -> {},
                    Map.of(variable, "-Xmx100m -Dotel.service.name=x"), JAVA, "-jar", app);
            add("debugger in " + variable, refused("debug"), bundle -> {},
                    Map.of(variable, "-agentlib:jdwp=transport=dt_socket,server=y,suspend=n,quiet=y,address=127.0.0.1:0"),
                    JAVA, "-jar", app);
            add("agent in " + variable, "application started, netdata-other, other agent\n", bundle -> {},
                    Map.of(variable, otherAgent), JAVA, "-jar", app);
        }
        // A second agent must not get into the JVM, whatever the order.
        String refusedOther = "application started, netdata-other, other agent\n";
        add("agent on the command line", refusedOther, JAVA, otherAgent, "-jar", app);
        add("agent before the launcher", refusedOther, bundle -> {},
                Map.of("JDK_JAVA_OPTIONS", otherAgent + " LAUNCHER"), JAVA, "-jar", app);
        add("agent before the launcher on the command line", refusedOther, bundle -> {},
                Map.of("JDK_JAVA_OPTIONS", ""), JAVA, otherAgent, "LAUNCHER", "-jar", app);
        add("agent after the launcher on the command line", refusedOther, bundle -> {},
                Map.of("JDK_JAVA_OPTIONS", ""), JAVA, "LAUNCHER", otherAgent, "-jar", app);
        add("other options in the variable", refused("options"), bundle -> {},
                Map.of("JDK_JAVA_OPTIONS", "LAUNCHER -Dtest.variable=x"), JAVA, "-jar", app);
        add("only on the command line", STARTED, bundle -> {}, Map.of("JDK_JAVA_OPTIONS", ""),
                JAVA, "LAUNCHER", "-jar", app);
    }

    /** Returns null when the application behaves as expected. */
    private String run(Case test, int number) throws Exception {
        Path bundle = root.resolve("bundle" + number);
        bundle(bundle);
        test.damage.apply(bundle);
        String option = "-javaagent:" + bundle.resolve(LAUNCHER);
        var command = Stream.of(test.command)
                .map(argument -> argument.replace("LAUNCHER", option).replace("BUNDLE", bundle.toString()));
        var builder = new ProcessBuilder(command.toList()).directory(root.toFile());
        builder.environment().keySet().removeIf(name -> name.contains("JAVA") || name.toLowerCase().startsWith("otel"));
        builder.environment().put("JDK_JAVA_OPTIONS", option);
        test.environment.forEach((name, value) -> {
            if (value.isEmpty()) builder.environment().remove(name);
            else builder.environment().put(name, value.replace("LAUNCHER", option));
        });
        Path errors = root.resolve("errors" + number);
        Process process = builder.redirectError(errors.toFile()).start();
        String output = new String(process.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
        if (!process.waitFor(60, TimeUnit.SECONDS)) throw new AssertionError(test.name);
        // The JVM announces options from variables itself.
        List<String> messages = Files.readAllLines(errors).stream()
                .filter(line -> !line.matches("(NOTE: )?Picked up .*JAVA_.*OPTIONS: .*")).toList();
        if (output.equals(test.output) && messages.isEmpty() && process.exitValue() == 0) return null;
        return test.name + ": exit code " + process.exitValue() + ", output " + output + ", errors " + messages;
    }

    /** The JVM stops when it does not know the version of a class file. */
    private static void testClassFiles() throws IOException {
        for (String name : List.of("Launcher.class", "Launcher$1.class", "Eligibility.class", "Memory.class")) {
            byte[] data = launcherEntry(name);
            require(data[6] == 0 && data[7] == 52);
        }
    }

    private static final long MIB = 1 << 20;

    /**
     * What a process sees: the memory of the host, its cgroup, its own memory, and the files of its cgroup, of
     * the one around it and of the root.
     */
    private static final class FakeProcess {
        private final Path proc;
        private final Path service;

        FakeProcess(Path root) throws IOException {
            proc = Files.createTempDirectory(root, "proc");
            service = proc.resolve("cgroups/system.slice/shop.service");
            Files.createDirectories(service);
            Files.createDirectory(proc.resolve("7"));
            host(1 << 20);
            cgroup("0::/system.slice/shop.service\n");
            Files.writeString(proc.resolve("7/smaps_rollup"),
                    "Rss:  999999 kB\nPss_Anon:  40960 kB\nPss_Shmem:  8192 kB\n");
            for (Path group = service; !group.equals(proc); group = group.getParent()) {
                Files.writeString(group.resolve("cgroup.controllers"), "");
            }
            limit(service, "max", "max", 0, 0);
            limit(service.getParent(), "max", "max", 0, 0);
        }

        FakeProcess host(long available) throws IOException {
            return write("meminfo", "MemTotal:  2097152 kB\nMemAvailable:  " + available * 1024 + " kB\n");
        }

        FakeProcess cgroup(String groups) throws IOException {
            return write("7/cgroup", groups);
        }

        FakeProcess write(String file, String content) throws IOException {
            Files.writeString(proc.resolve(file), content);
            return this;
        }

        FakeProcess delete(String file) throws IOException {
            Files.delete(proc.resolve(file));
            return this;
        }

        /** Sizes are in MiB. */
        FakeProcess limit(Path group, Object max, Object high, long current, long inactiveFiles) throws IOException {
            Files.writeString(group.resolve("memory.max"), bytes(max));
            Files.writeString(group.resolve("memory.high"), bytes(high));
            Files.writeString(group.resolve("memory.current"), bytes(current));
            Files.writeString(group.resolve("memory.stat"),
                    "anon 5\ninactive_file " + bytes(inactiveFiles) + "file 7\n");
            return this;
        }

        private static String bytes(Object size) {
            return (size instanceof Number number ? String.valueOf(number.longValue() * MIB) : size) + "\n";
        }

        Memory memory() {
            return new Memory(proc, "7", proc.resolve("cgroups"));
        }

        void start(String refusal) {
            start(refusal, 320, 0);
        }

        void start(String refusal, long heap, double share) {
            require(Objects.equals(memory().refuseStart(heap * MIB, share), refusal));
        }

        void load(String refusal) {
            load(refusal, 64, 0);
        }

        void load(String refusal, long maximumHeap, long residentHeap) {
            require(Objects.equals(memory().refuseLoad(maximumHeap * MIB, residentHeap * MIB, 0), refusal));
        }
    }

    /** The number for the user has a reserve. */
    private static String missing(String kind, long mebibytes) {
        return kind + (mebibytes + 16);
    }

    /** Starts without -Xmx below this limit. Java takes a share of it for the heap, but not less than 124 MiB. */
    private static String startBelow(Path root, long limit, double share) throws IOException {
        var process = new FakeProcess(root);
        process.limit(process.service, limit, "max", 60, 0);
        return process.memory().refuseStart(Math.max((long) (share * limit * MIB), 124 * MIB), share);
    }

    /** The same below two limits. This much is free below the other one, and both have grown by the last number. */
    private static String startBelow(Path root, long limit, long free, long more) throws IOException {
        var process = new FakeProcess(root);
        process.limit(process.service, limit + more, "max", 60, 0);
        process.limit(process.service.getParent(), 9000 + more, "max", 9000 - free, 0);
        return process.memory().refuseStart((limit + more) * MIB / 4, 0.25);
    }

    /** Whatever part of the memory is heap: when the answer without contact is a refusal, the load is refused, too. */
    private static void testLoadWithoutContact(Path root) throws IOException {
        int refusals = 0;
        for (long own : new long[] {0, 48, 150, 208, 300, 600, 1100}) {
            for (boolean host : new boolean[] {false, true}) {
                for (long room = 250; room < 900; room += 50) {
                    var process = new FakeProcess(root)
                            .write("7/smaps_rollup", "Pss_Anon:  " + own * 1024 + " kB\nPss_Shmem:  0 kB\n");
                    if (host) process.host(room);
                    else process.limit(process.service, 2000, "max", 2000 - room, 0);
                    for (long maximum : new long[] {64, 200, 320, 512, 1024}) {
                        if (process.memory().refuseLoad(maximum * MIB, 0) == null) continue;
                        refusals++;
                        for (long heap = 0; heap <= Math.min(own, maximum); heap += 10) {
                            require(process.memory().refuseLoad(maximum * MIB, heap * MIB, 0) != null);
                        }
                    }
                }
            }
        }
        require(refusals > 100);
        // A JVM with more outside its heap than expected still needs 256 MiB there.
        var large = new FakeProcess(root).write("7/smaps_rollup", "Pss_Anon:  1048576 kB\nPss_Shmem:  0 kB\n");
        large.limit(large.service, 2000, "max", 1745, 0);
        require(missing("M", 1).equals(large.memory().refuseLoad(320 * MIB, 0)));
        large.limit(large.service, 2000, "max", 1744, 0);
        require(large.memory().refuseLoad(320 * MIB, 0) == null);
    }

    private static void testMemory(Path root) throws IOException {
        // A start needs 320 MiB of heap, 10 MiB for its tables and 464 MiB for the rest, and 48 MiB of that
        // are in use. A load needs 64 MiB, 2 MiB and the same rest.
        for (long missing : new long[] {0, 5}) {
            String refusal = missing == 0 ? null : missing("M", missing);
            for (int level = 0; level < 3; level++) {
                for (boolean high : new boolean[] {false, true}) {
                    var process = new FakeProcess(root);
                    Path group = process.service;
                    for (int i = 0; i < level; i++) group = group.getParent();
                    Object max = high ? 9999 : 1000;
                    Object other = high ? 1000 : "max";
                    // 20 MiB are files that the kernel can drop.
                    process.limit(group, max, other, 1000 - 746 + 20 + missing, 20).start(refusal);
                    process.limit(group, max, other, 1000 - 482 + 20 + missing, 20).load(refusal);
                }
            }
            // The host needs room for 256 of the 320 MiB.
            refusal = missing == 0 ? null : missing("H", missing);
            new FakeProcess(root).host(256 + 8 + 416 - missing).start(refusal);
            new FakeProcess(root).host(482 - missing).load(refusal);
        }
        // A part of a MiB counts as one, and the word has six digits at most.
        new FakeProcess(root).write("cgroups/system.slice/memory.max", "1\n").load(missing("M", 482));
        new FakeProcess(root).write("cgroups/system.slice/memory.current", "9000000000000000\n")
                .write("cgroups/system.slice/memory.max", "1\n").load("M999999");
        // A process that already uses more than expected needs 160 MiB for the agent, and 256 MiB after a load.
        var large = new FakeProcess(root).write("7/smaps_rollup", "Pss_Anon:  1048576 kB\nPss_Shmem:  0 kB\n");
        large.limit(large.service, 2000, "max", 1841, 0).start(missing("M", 1));
        large.limit(large.service, 2000, "max", 1840, 0).start(null);
        // After a load, that has the agent already. The next start needs no more than the process has.
        large.limit(large.service, 2000, "max", 2000, 0);
        require(large.memory().refuseRestart(320 * MIB, 0) == null);
        require(missing("M", 1024 + 32 + 464 - 1024).equals(large.memory().refuseRestart(1024 * MIB, 0)));
        large.limit(large.service, 2000, "max", 1745, 0).load(missing("M", 1), 320, 320);
        large.limit(large.service, 2000, "max", 1744, 0).load(null, 320, 320);
        // An application that is still starting uses only 100 MiB outside its heap, so 364 are to come. The heap
        // can grow by 256 MiB, and its tables by 8.
        var young = new FakeProcess(root).write("7/smaps_rollup", "Pss_Anon:  167936 kB\nPss_Shmem:  0 kB\n");
        young.limit(young.service, 1000, "max", 1000 - 628, 0).load(null, 320, 64);
        young.limit(young.service, 1000, "max", 1000 - 627, 0).load(missing("M", 1), 320, 64);
        // Without its own memory, all of the need counts.
        var unknown = new FakeProcess(root).delete("7/smaps_rollup");
        unknown.limit(unknown.service, 1000, "max", 1000 - 794, 0).start(null);
        unknown.limit(unknown.service, 1000, "max", 1000 - 793, 0).start(missing("M", 1));

        testLoadWithoutContact(root);

        // Without -Xmx, a higher limit also makes the heap larger. The number must be enough for that, too.
        for (double share : new double[] {0.25, 0.5, 0.75, 0.9}) {
            for (long limit : new long[] {200, 300, 450, 600, 900}) {
                String refusal = startBelow(root, limit, share);
                if (refusal == null) continue;
                long enough = limit + Long.parseLong(refusal.substring(1)) - 16;
                require(startBelow(root, enough, share) == null);
                require(startBelow(root, enough - 2, share) != null);
            }
        }
        // The number is for every limit. A smaller one around the own group must have room for the larger heap, too.
        String refusal = startBelow(root, 512, 300, 0);
        long more = Long.parseLong(refusal.substring(1)) - 16;
        require(startBelow(root, 512, 300, more) == null);
        require(startBelow(root, 512, 300, more - 2) != null);
        // The heap takes all of a higher limit.
        var greedy = new FakeProcess(root);
        greedy.limit(greedy.service, 1000, "max", 60, 0).start("M999999", 1000, 1);
        // It does not follow the limit of a group around it, or one that Java does not know.
        greedy.limit(greedy.service, 4000, "max", 60, 0);
        greedy.limit(greedy.service.getParent(), 1000, "max", 1000 - 746 + 5, 0).start(missing("M", 5), 320, 0.25);
        var throttled = new FakeProcess(root);
        throttled.limit(throttled.service, "max", 1000, 1000 - 746 + 5, 0).start(missing("M", 5), 320, 0.25);

        require(Memory.heapShare(List.of("-Dx=y")) == 0.25);
        require(Memory.heapShare(List.of("-XX:MaxRAMPercentage=50", "-XX:MaxRAMPercentage=75.0")) == 0.75);
        require(Memory.heapShare(List.of("-XX:MaxRAMPercentage=75.0", "-Xmx1g")) == 0);
        require(Memory.heapShare(List.of("-XX:MaxHeapSize=1g")) == 0);
        require(Memory.heapShare(List.of("-XX:MaxRAM=1g", "-XX:MaxRAMPercentage=50")) == 0);
        require(Memory.heapShare(List.of("-XX:MaxRAMFraction=2")) == 0.5);
        require(Memory.heapShare(List.of("-XX:MaxRAMPercentage=10", "-XX:MaxRAMFraction=2")) == 0.1);

        // A group without memory accounting has no limits.
        var plain = new FakeProcess(root);
        for (String file : List.of("memory.max", "memory.high", "memory.current", "memory.stat")) {
            plain.delete("cgroups/system.slice/shop.service/" + file);
        }
        plain.start(null);
        plain.load(null);
        plain.delete("cgroups/system.slice/shop.service/cgroup.controllers").start("MAX");

        // A namespace hides the limits above from the application, but not from the Attach client.
        new FakeProcess(root).cgroup("0::/\n").start("CGROUP");
        new FakeProcess(root).cgroup("0::/\n").load(null);
        for (String groups : List.of("", "4:memory:/shop\n0::/shop\n", "0::/../shop\n", "0::relative\n")) {
            new FakeProcess(root).cgroup(groups).load("CGROUP");
        }
        new FakeProcess(root).cgroup("0::/other.slice\n").load("MAX");
        new FakeProcess(root).delete("7/cgroup").load("CGROUP");
        new FakeProcess(root).delete("meminfo").load("MEMINFO");
        new FakeProcess(root).write("meminfo", "MemTotal: 5 kB\n").load("MEMINFO");
        var limited = new FakeProcess(root);
        limited.limit(limited.service, 1000, "max", 0, 0).load(null);
        for (String file : List.of("max", "high", "current", "stat")) {
            var process = new FakeProcess(root);
            process.limit(process.service, 1000, "max", 0, 0)
                    .write("cgroups/system.slice/shop.service/memory." + file, "?\n").load(file.toUpperCase());
        }

        require(new FakeProcess(root).memory().visible() == 2048 * MIB);
        limited.limit(limited.service, 1000, "max", 0, 0);
        require(limited.memory().visible() == 1000 * MIB);
        require(plain.memory().visible() == 2048 * MIB);
        // The files of a real host.
        require(new Memory(Path.of("/proc"), "self", Path.of("/sys/fs/cgroup")).refuseLoad(0, 0, 0) == null);
    }

    public static void main(String[] args) throws Exception {
        testClassFiles();
        Path root = Files.createTempDirectory("netdata-launcher").toRealPath();
        var pool = Executors.newFixedThreadPool(4);
        try {
            testMemory(root);
            var test = new LauncherTest(root);
            test.addCases();
            List<Future<String>> results = new ArrayList<>();
            for (int i = 0; i < test.cases.size(); i++) {
                int number = i;
                results.add(pool.submit(() -> test.run(test.cases.get(number), number)));
            }
            List<String> failures = new ArrayList<>();
            for (var result : results) {
                if (result.get() != null) failures.add(result.get());
            }
            if (!failures.isEmpty()) throw new AssertionError(String.join("\n", failures));
            System.out.println("Applications started in all " + results.size() + " launches with the launcher");
        } finally {
            pool.shutdown();
            try (Stream<Path> files = Files.walk(root)) {
                files.sorted(java.util.Comparator.reverseOrder()).forEach(file -> file.toFile().delete());
            }
        }
    }
}
