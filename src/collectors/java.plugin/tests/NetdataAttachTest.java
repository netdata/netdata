// SPDX-License-Identifier: GPL-3.0-or-later

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Properties;
import java.util.jar.JarEntry;
import java.util.jar.JarOutputStream;
import java.util.jar.Manifest;

/** Standalone checks. Does not contact a JVM or require elevated privileges. */
public final class NetdataAttachTest {
    private static void require(boolean condition) {
        if (!condition) throw new AssertionError();
    }

    private static void testArchive(String boot, String mvc, String tomcat, String hikari,
                                    boolean supported, String... extra) throws Exception {
        Path file = Files.createTempFile("netdata-attach", ".jar");
        try {
            var manifest = new Manifest();
            var attributes = manifest.getMainAttributes();
            attributes.putValue("Manifest-Version", "1.0");
            attributes.putValue("Main-Class", "org.springframework.boot.loader.launch.JarLauncher");
            attributes.putValue("Spring-Boot-Version", boot);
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
            require(NetdataAttach.supportedJar(file) == supported);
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
    }

    private static void testJVMs() {
        Properties system = new Properties();
        system.setProperty("java.vm.name", "OpenJDK 64-Bit Server VM");
        system.setProperty("os.arch", "amd64");
        require(!NetdataAttach.supportedJVM(system));
        for (String vendor : new String[]{"Eclipse Adoptium", "Amazon.com Inc.", "Debian", "Other"}) {
            system.setProperty("java.vendor", vendor);
            for (String major : new String[]{"11", "17", "21", "24", "25", "26"}) {
                system.setProperty("java.specification.version", major);
                boolean supported = switch (major) {
                    case "17", "25" -> vendor.equals("Eclipse Adoptium") || vendor.equals("Amazon.com Inc.");
                    case "21" -> !vendor.equals("Other");
                    default -> false;
                };
                require(NetdataAttach.supportedJVM(system) == supported);
            }
        }
        system.setProperty("java.vendor", "Eclipse Adoptium");
        system.setProperty("java.specification.version", "21");
        system.setProperty("os.arch", "aarch64");
        require(!NetdataAttach.supportedJVM(system));
        system.setProperty("os.arch", "amd64");
        system.setProperty("java.vm.name", "Eclipse OpenJ9 VM");
        require(!NetdataAttach.supportedJVM(system));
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
        Properties system = new Properties();
        require(NetdataAttach.compatibleConfiguration(system, "PATH=/usr/bin\0"));
        for (String key : new String[]{"OTEL_METRICS_EXPORTER", "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS",
                "_JAVA_OPTIONS", "otel.javaagent.configuration-file"}) {
            require(!NetdataAttach.compatibleConfiguration(system, "ABC=1\0" + key + "=other\0"));
        }
        for (String key : new String[]{"otel.javaagent.configuration-file", "OTEL.EXPORTER.OTLP.HEADERS",
                "otel-instrumentation-common-default-enabled"}) {
            system.setProperty(key, "other");
            require(!NetdataAttach.compatibleConfiguration(system, ""));
            system.remove(key);
        }
        testJVMs();
        testApplications();
        System.out.println("Java launch, configuration and application checks passed");
    }
}
