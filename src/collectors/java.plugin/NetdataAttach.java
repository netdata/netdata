// SPDX-License-Identifier: GPL-3.0-or-later

import com.sun.tools.attach.VirtualMachine;
import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Locale;
import java.util.Properties;
import java.util.jar.JarFile;
import java.util.stream.Stream;

/** Runs only as the target user. Policy and identity grants come from the supervisor. */
public final class NetdataAttach {
    static String agentOptions(String agent, String config) {
        String options = "otel.javaagent.configuration-file=" + config;
        // The HotSpot listener receives the agent and its options as one argument.
        if ((agent + "=" + options).getBytes(StandardCharsets.UTF_8).length > 1024) {
            throw new IllegalArgumentException();
        }
        return options;
    }

    private static String readBounded(Path file, int maximum) throws IOException {
        try (InputStream input = Files.newInputStream(file)) {
            byte[] data = input.readNBytes(maximum + 1);
            if (data.length > maximum) throw new IOException();
            return new String(data, StandardCharsets.UTF_8);
        }
    }

    private static boolean isOtelSetting(String key) {
        return key.toLowerCase(Locale.ROOT).replace('_', '.').replace('-', '.').startsWith("otel.");
    }

    static boolean compatibleConfiguration(Properties properties, String environment) {
        for (String key : properties.stringPropertyNames()) {
            if (isOtelSetting(key)) return false;
        }
        for (int start = 0; start < environment.length();) {
            int end = environment.indexOf('\0', start);
            if (end < 0) return false;
            int separator = environment.indexOf('=', start);
            if (separator <= start || separator >= end) return false;
            String key = environment.substring(start, separator);
            if (isOtelSetting(key) || key.equals("JAVA_TOOL_OPTIONS") || key.equals("_JAVA_OPTIONS")
                    || key.equals("JDK_JAVA_OPTIONS")) return false;
            start = end + 1;
        }
        return true;
    }

    static boolean supportedJVM(Properties system) {
        if (!"OpenJDK 64-Bit Server VM".equals(system.getProperty("java.vm.name"))
                || !"amd64".equals(system.getProperty("os.arch"))) return false;
        String version = system.getProperty("java.specification.version", "");
        String vendor = system.getProperty("java.vendor", "");
        return switch (vendor) {
            case "Eclipse Adoptium", "Amazon.com Inc." ->
                    version.equals("17") || version.equals("21") || version.equals("25");
            case "Debian" -> version.equals("21");
            default -> false;
        };
    }

    // A qualified JAR has one version of each library. Spring Boot also ships
    // sibling artifacts such as spring-boot-autoconfigure and spring-boot-web.
    private static boolean hasOnlyVersion(JarFile jar, String name, String version) {
        String prefix = "BOOT-INF/lib/" + name + "-";
        String expected = prefix + version + ".jar";
        var matches = jar.stream().map(entry -> entry.getName())
                .filter(path -> path.startsWith(prefix) && path.endsWith(".jar"))
                .filter(path -> !name.equals("spring-boot") || Character.isDigit(path.charAt(prefix.length())))
                .limit(2).toList();
        return matches.size() == 1 && matches.get(0).equals(expected);
    }

    private static boolean hasStack(JarFile jar, String mvc, String tomcat, String hikari) {
        return hasOnlyVersion(jar, "spring-webmvc", mvc)
                && hasOnlyVersion(jar, "tomcat-embed-core", tomcat)
                && hasOnlyVersion(jar, "HikariCP", hikari);
    }

    static boolean supportedJar(Path file) throws IOException {
        if (!Files.isRegularFile(file)) return false;
        try (JarFile jar = new JarFile(file.toFile(), false)) {
            var manifest = jar.getManifest();
            if (manifest == null) return false;
            var attributes = manifest.getMainAttributes();
            if (!"org.springframework.boot.loader.launch.JarLauncher".equals(attributes.getValue("Main-Class"))
                    || attributes.getValue("Launcher-Agent-Class") != null) return false;
            String boot = attributes.getValue("Spring-Boot-Version");
            if (boot == null || !hasOnlyVersion(jar, "spring-boot", boot)) return false;
            return switch (boot) {
                case "3.2.11" -> hasStack(jar, "6.1.14", "10.1.31", "5.0.1");
                case "3.2.12" -> hasStack(jar, "6.1.15", "10.1.33", "5.0.1");
                case "3.3.12" -> hasStack(jar, "6.1.20", "10.1.41", "5.1.0");
                case "3.3.13" -> hasStack(jar, "6.1.21", "10.1.42", "5.1.0");
                case "3.4.11" -> hasStack(jar, "6.2.12", "10.1.48", "5.1.0");
                case "3.4.12" -> hasStack(jar, "6.2.14", "10.1.49", "5.1.0");
                case "3.5.7" -> hasStack(jar, "6.2.12", "10.1.48", "6.3.3");
                case "3.5.8" -> hasStack(jar, "6.2.14", "10.1.49", "6.3.3");
                case "4.0.1" -> hasStack(jar, "7.0.2", "11.0.15", "7.0.2");
                case "4.0.2" -> hasStack(jar, "7.0.3", "11.0.15", "7.0.2");
                default -> false;
            };
        }
    }

    // Inspect an open JAR, not just a pathname that could have been replaced
    // since launch. Application arguments following -jar are never interpreted.
    private static String supportedApplication(Path proc) throws IOException {
        String[] argv = readBounded(proc.resolve("cmdline"), 64 * 1024).split("\u0000");
        for (int i = 1; i + 1 < argv.length; i++) {
            if (!argv[i].equals("-jar")) continue;
            String launch = argv[i + 1];
            Path jar = launch.startsWith("/") ? proc.resolve("root" + launch) : proc.resolve("cwd").resolve(launch);
            try (Stream<Path> descriptors = Files.list(proc.resolve("fd"))) {
                for (var it = descriptors.iterator(); it.hasNext();) {
                    Path fd = it.next();
                    try {
                        if (!Files.isSameFile(jar, fd)) continue;
                    } catch (IOException ignored) {
                        continue; // An unrelated descriptor may have closed.
                    }
                    return supportedJar(fd) ? launch : null;
                }
            }
        }
        return null;
    }

    private static boolean compatibleProcess(Path proc, Properties properties) throws IOException {
        if (!compatibleConfiguration(properties, readBounded(proc.resolve("environ"), 8 * 1024 * 1024))) return false;
        // A dynamically installed Java agent need not leave a launch option
        // or set a version property. Treat an existing instrumentation VM as owned.
        try (Stream<String> maps = Files.lines(proc.resolve("maps"))) {
            return maps.noneMatch(line -> line.contains("/libinstrument.so") || line.contains("/libjdwp.so"));
        }
    }

    private static void requestGrant(BufferedReader in, String stage) throws IOException {
        System.out.println(stage);
        System.out.flush();
        if (!stage.equals(in.readLine())) throw new IOException();
    }

    public static void main(String[] args) {
        String outcome = "BLOCKED";
        try {
            if (args.length != 3 || !args[0].matches("[1-9][0-9]*")
                    || !args[1].matches("/[A-Za-z0-9._/-]+")
                    || !args[2].matches("/proc/[0-9]+/fd/[0-9]+")) throw new IllegalArgumentException();
            String pid = args[0];
            String agent = args[1];
            String options = agentOptions(agent, args[2]);
            Path proc = Path.of("/proc", pid);
            String launch = supportedApplication(proc);
            if (launch == null) {
                System.out.println("STACK");
                return;
            }
            if (!compatibleProcess(proc, new Properties())) {
                System.out.println("CONFIG");
                return;
            }
            var in = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.US_ASCII));
            requestGrant(in, "CONTACT");
            VirtualMachine vm = VirtualMachine.attach(pid);
            try {
                Properties system = vm.getSystemProperties();
                if (!supportedJVM(system)) {
                    outcome = "JDK";
                } else if (!compatibleProcess(proc, system)) {
                    outcome = "CONFIG";
                } else if (!launch.equals(system.getProperty("java.class.path"))
                        || !launch.equals(supportedApplication(proc))) {
                    outcome = "STACK";
                } else {
                    requestGrant(in, "LOAD");
                    outcome = "UNKNOWN";
                    vm.loadAgent(agent, options);
                    outcome = "ACK";
                }
            } finally {
                vm.detach();
            }
        } catch (Throwable ignored) {
            // Diagnostics may contain target-controlled data or configuration.
        }
        System.out.println(outcome);
    }
}
