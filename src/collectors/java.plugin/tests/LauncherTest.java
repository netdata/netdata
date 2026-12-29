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
                    var names = new TreeSet<String>();
                    try (var tasks = Files.newDirectoryStream(Path.of("/proc/self/task"))) {
                        for (Path task : tasks) {
                            try {
                                names.add(Files.readString(task.resolve("comm")).trim());
                            } catch (java.io.IOException e) {
                                // The thread has ended.
                            }
                        }
                    }
                    for (String name : names) {
                        if (name.startsWith("netdata-")) line.append(", ").append(name);
                    }
                    if (System.getProperty("test.other") != null) line.append(", other agent");
                    System.out.println(line);
                    if (args.length > 0) System.exit(new ProcessBuilder(args).inheritIO().start().waitFor());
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

        add("other libraries", refused("stack"), JAVA, "-jar", other);
        add("other processor", refused("jdk"), JAVA, "-Dos.arch=aarch64", "-jar", app);
        add("OpenTelemetry property", refused("config"), JAVA, "-Dotel.service.name=x", "-jar", app);
        // Later versions do not start with a security manager.
        if (Runtime.version().feature() < 24) {
            add("security manager", refused("config"), JAVA, "-Djava.security.manager=allow", "-jar", app);
        }
        add("debugger", refused("config"), JAVA,
                "-agentlib:jdwp=transport=dt_socket,server=y,suspend=n,quiet=y,address=127.0.0.1:0", "-jar", app);
        for (String variable : List.of("OTEL_SERVICE_NAME", "otel.service.name", "_JAVA_OPTIONS",
                "JAVA_TOOL_OPTIONS")) {
            add("variable " + variable, refused("config"), bundle -> {}, Map.of(variable, "-Dtest.variable=x"),
                    JAVA, "-jar", app);
        }
        // A second agent must not get into the JVM, whatever the order.
        String refusedOther = "application started, netdata-config, other agent\n";
        add("agent on the command line", refusedOther, JAVA, otherAgent, "-jar", app);
        add("agent before the launcher", refusedOther.replace("config", "options"), bundle -> {},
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
        for (String name : List.of("Launcher.class", "Launcher$1.class", "Eligibility.class")) {
            byte[] data = launcherEntry(name);
            require(data[6] == 0 && data[7] == 52);
        }
    }

    /**
     * One case has the memory of the host in KiB, the cgroups of the process, and for both groups and the root
     * memory.max, memory.high and memory.current.
     */
    private static void testMemory(Path root, boolean enough, String host, String groups, String... limits)
            throws IOException {
        Path proc = Files.createTempDirectory(root, "proc");
        Path group = Files.createDirectories(proc.resolve("cgroups/system.slice/shop.service"));
        Files.writeString(proc.resolve("meminfo"), "MemTotal:  1 kB\n" + host);
        Files.writeString(Files.createDirectory(proc.resolve("self")).resolve("cgroup"), groups);
        for (String limit : limits) {
            String[] values = limit.split(" ");
            Files.writeString(group.resolve("memory.max"), values[0] + "\n");
            if (values.length > 1) Files.writeString(group.resolve("memory.high"), values[1] + "\n");
            if (values.length > 2) Files.writeString(group.resolve("memory.current"), values[2] + "\n");
            group = group.getParent();
        }
        require(Launcher.hasMemory(proc, proc.resolve("cgroups"), 256 << 20) == enough);
    }

    private static void testMemory(Path root) throws IOException {
        // 256 MiB of heap and 96 MiB for the agent.
        String host = "MemAvailable:   360448 kB\n";
        String service = "0::/system.slice/shop.service\n";
        // In addition, 1 MiB is in use.
        String limit = String.valueOf(353 << 20);
        String enough = " " + (1 << 20);
        String tooMuch = " " + ((1 << 20) + 1);
        String none = "max max";
        testMemory(root, true, host, service, none, none);
        testMemory(root, true, host, service, limit + " max" + enough, "max " + limit + enough);
        for (String full : new String[] {limit + " max" + tooMuch, "max " + limit + tooMuch,
                limit + " " + (1L << 40) + tooMuch, (1L << 40) + " " + limit + tooMuch}) {
            testMemory(root, false, host, service, full, none);
            testMemory(root, false, host, service, none, full);
            // Only the root of a namespace has limits.
            testMemory(root, false, host, service, none, none, full);
        }
        testMemory(root, true, host, service, none, none, limit + " max" + enough);
        // The namespace of a service hides the limits above, whatever its root says.
        testMemory(root, false, host, "0::/\n", none, none);
        testMemory(root, false, host, "0::/\n", none, none, none);
        testMemory(root, false, "MemAvailable:   360447 kB\n", service, none, none);
        testMemory(root, false, "", service, none, none);
        testMemory(root, false, host, service, "1 max", none);
        testMemory(root, false, host, service, "max 1", none);
        testMemory(root, false, host, service, "max", none);
        testMemory(root, false, host, service, none);
        testMemory(root, false, host, "0::/other.slice\n", none, none);
        testMemory(root, false, host, "4:memory:/\n", none, none);
        require(Launcher.hasMemory(Path.of("/proc"), Path.of("/sys/fs/cgroup"), 1 << 20));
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
