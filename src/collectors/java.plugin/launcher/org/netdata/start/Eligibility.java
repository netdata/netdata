// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.start;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Arrays;
import java.util.Enumeration;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Properties;
import java.util.jar.Attributes;
import java.util.jar.JarEntry;
import java.util.jar.JarFile;
import java.util.jar.Manifest;

/**
 * Decides which applications can have the agent. The launcher and the Attach client share it, so that
 * both ways give the same answer. It must run on Java 8, because the launcher does.
 */
public final class Eligibility {
    /** Unsupported libraries of the application. */
    public static final String STACK = "STACK";
    /** Another agent, or a setting that would change the agent. */
    public static final String CONFIG = "CONFIG";
    /** The application has options in the variable of the launch option. */
    public static final String OPTIONS = "OPTIONS";
    /** Unsupported Java version, vendor or runtime. */
    public static final String JDK = "JDK";

    /** The variable that start.env sets. */
    public static final String LAUNCH_VARIABLE = "JDK_JAVA_OPTIONS";

    private static final String AGENT_OPTION = "-javaagent:";

    /** The rows are Spring Boot, Spring MVC, Tomcat and HikariCP. */
    private static final String[][] STACKS = {
        {"3.2.11", "6.1.14", "10.1.31", "5.0.1"},
        {"3.2.12", "6.1.15", "10.1.33", "5.0.1"},
        {"3.3.12", "6.1.20", "10.1.41", "5.1.0"},
        {"3.3.13", "6.1.21", "10.1.42", "5.1.0"},
        {"3.4.11", "6.2.12", "10.1.48", "5.1.0"},
        {"3.4.12", "6.2.14", "10.1.49", "5.1.0"},
        {"3.5.7", "6.2.12", "10.1.48", "6.3.3"},
        {"3.5.8", "6.2.14", "10.1.49", "6.3.3"},
        {"4.0.1", "7.0.2", "11.0.15", "7.0.2"},
        {"4.0.2", "7.0.3", "11.0.15", "7.0.2"},
    };

    private Eligibility() {}

    public static boolean supportedVersion(String specification) {
        return Arrays.asList("17", "21", "25").contains(specification);
    }

    public static boolean supportedVendor(String vendor, String specification) {
        return "Eclipse Adoptium".equals(vendor) || "Amazon.com Inc.".equals(vendor)
                || "Debian".equals(vendor) && "21".equals(specification);
    }

    public static boolean supportedJVM(Properties system) {
        String version = system.getProperty("java.specification.version");
        return "OpenJDK 64-Bit Server VM".equals(system.getProperty("java.vm.name"))
                && "amd64".equals(system.getProperty("os.arch"))
                && supportedVersion(version) && supportedVendor(system.getProperty("java.vendor"), version);
    }

    /** Refuses settings of another telemetry setup, and a security manager, which the agent does not support. */
    public static boolean compatibleProperties(Properties system) {
        for (String key : system.stringPropertyNames()) {
            if (isOtelSetting(key)) return false;
        }
        String securityManager = system.getProperty("java.security.manager");
        return securityManager == null || securityManager.equals("disallow");
    }

    /**
     * Returns why the environment of the application rules out the agent, or null. Only the launch option
     * of this launcher is accepted. Without a launcher, no option is.
     */
    public static String refuseVariables(Iterable<Map.Entry<String, String>> environment, Path launcher) {
        String refusal = null;
        for (Map.Entry<String, String> variable : environment) {
            String name = variable.getKey();
            if (isOtelSetting(name) || name.equals("JAVA_TOOL_OPTIONS") || name.equals("_JAVA_OPTIONS")) return CONFIG;
            if (name.equals(LAUNCH_VARIABLE) && !isLaunchOption(variable.getValue(), launcher)) refusal = OPTIONS;
        }
        return refusal;
    }

    private static boolean isOtelSetting(String key) {
        return key.toLowerCase(Locale.ROOT).replace('_', '.').replace('-', '.').startsWith("otel.");
    }

    /**
     * Finds agents and debuggers in the arguments of a JVM, whatever their order and wherever they come
     * from. Only the launch option of this launcher is accepted.
     */
    public static boolean hasOtherAgent(List<String> arguments, Path launcher) {
        for (String argument : arguments) {
            if (argument.startsWith("-agentlib:") || argument.startsWith("-agentpath:") || argument.startsWith("-Xrun")
                    || argument.startsWith(AGENT_OPTION) && !isLaunchOption(argument, launcher)) return true;
        }
        return false;
    }

    /** Compares files, because the path in the option can contain symbolic links. */
    public static boolean isLaunchOption(String option, Path launcher) {
        if (option == null || launcher == null || !option.startsWith(AGENT_OPTION)) return false;
        try {
            return Files.isSameFile(Paths.get(option.substring(AGENT_OPTION.length())), launcher);
        } catch (IOException | RuntimeException e) {
            return false;
        }
    }

    public static boolean supportedJar(Path file) throws IOException {
        if (!Files.isRegularFile(file)) return false;
        try (JarFile jar = new JarFile(file.toFile(), false)) {
            Manifest manifest = jar.getManifest();
            if (manifest == null) return false;
            Attributes attributes = manifest.getMainAttributes();
            if (!"org.springframework.boot.loader.launch.JarLauncher".equals(attributes.getValue("Main-Class"))
                    || attributes.getValue("Launcher-Agent-Class") != null) return false;
            String boot = attributes.getValue("Spring-Boot-Version");
            for (String[] stack : STACKS) {
                if (stack[0].equals(boot)) {
                    return hasOnlyVersion(jar, "spring-boot", boot) && hasOnlyVersion(jar, "spring-webmvc", stack[1])
                            && hasOnlyVersion(jar, "tomcat-embed-core", stack[2])
                            && hasOnlyVersion(jar, "HikariCP", stack[3]);
                }
            }
            return false;
        }
    }

    // A qualified JAR has one version of each library. Spring Boot also ships
    // sibling artifacts such as spring-boot-autoconfigure and spring-boot-web.
    private static boolean hasOnlyVersion(JarFile jar, String name, String version) {
        String prefix = "BOOT-INF/lib/" + name + "-";
        boolean found = false;
        for (Enumeration<JarEntry> entries = jar.entries(); entries.hasMoreElements();) {
            String path = entries.nextElement().getName();
            if (!path.startsWith(prefix) || !path.endsWith(".jar")
                    || name.equals("spring-boot") && !Character.isDigit(path.charAt(prefix.length()))) continue;
            if (!path.equals(prefix + version + ".jar")) return false;
            found = true;
        }
        return found;
    }
}
