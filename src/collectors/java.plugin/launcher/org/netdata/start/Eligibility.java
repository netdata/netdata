// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.start;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Arrays;
import java.util.Enumeration;
import java.util.Iterator;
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
 *
 * <p>An answer is null when nothing stands against the agent. Otherwise it is one of the words below and what
 * it is about, separated by spaces. It never contains the value of an option or a variable. A thread name has room
 * for seven characters of the word. refusal.go in java.plugin explains the answers.
 */
public final class Eligibility {
    /** Not an executable JAR of Spring Boot that starts in the usual way. */
    public static final String STACK = "STACK";

    // A library in an unsupported version. The version follows with the lowest supported one of the same line, or
    // with the first and the last line. Instead, "none" or "several" can follow.
    private static final String BOOT = "BOOT";
    private static final String MVC = "MVC";
    private static final String TOMCAT = "TOMCAT";
    private static final String HIKARI = "HIKARI";

    // Something in the configuration of the JVM. Its name follows, or "-", and the variable that contains it.
    /** Another agent. */
    public static final String OTHER = "OTHER";
    public static final String DEBUG = "DEBUG";
    /** A setting of OpenTelemetry. It would change the agent. */
    private static final String OTEL = "OTEL";
    /** A security manager, which the agent does not support. */
    private static final String MANAGER = "MANAGER";
    /** A low limit for the memory of classes. The agent needs some, too, and without any, the application can end. */
    private static final String CLASSES = "CLASSES";
    /** An option that Netdata does not know. */
    private static final String FLAG = "FLAG";

    /** The application has options in the variable of the launch option. */
    public static final String OPTIONS = "OPTIONS";
    /** Unsupported Java version, vendor or runtime. */
    public static final String JDK = "JDK";

    /** The variable that start.env sets. */
    public static final String LAUNCH_VARIABLE = "JDK_JAVA_OPTIONS";

    /**
     * The lowest tested versions for each line of Spring Boot, in the order of LIBRARIES. Later patch releases of the
     * same lines are accepted. A new line needs a test with a real application first.
     */
    private static final String[][] LINES = {
        {"3.2.11", "6.1.14", "10.1.31", "5.0.1"},
        {"3.3.12", "6.1.20", "10.1.41", "5.1.0"},
        {"3.4.11", "6.2.12", "10.1.48", "5.1.0"},
        {"3.5.7", "6.2.12", "10.1.48", "6.3.3"},
        {"4.0.1", "7.0.2", "11.0.15", "7.0.2"},
        {"4.1.4", "7.0.12", "11.0.30", "7.0.2"},
        {"4.2.1", "7.1.1", "11.0.30", "7.1.0"},
    };

    private static final String[][] LIBRARIES = {
        {BOOT, "spring-boot"}, {MVC, "spring-webmvc"}, {TOMCAT, "tomcat-embed-core"}, {HIKARI, "HikariCP"},
    };

    private static final String NUMBER = "(0|[1-9][0-9]{0,5})";
    private static final String RELEASE = NUMBER + "[.]" + NUMBER + "[.]" + NUMBER;

    private static final String AGENT_OPTION = "-javaagent:";

    /** They change neither the program that runs nor what the agent needs. */
    private static final List<String> HARMLESS_OPTIONS = Arrays.asList(
            "-server", "-verbose", "--enable-preview",
            "-ea", "-enableassertions", "-da", "-disableassertions",
            "-esa", "-enablesystemassertions", "-dsa", "-disablesystemassertions");
    /** They are harmless, too, but the value can be the next word. */
    private static final List<String> HARMLESS_WITH_VALUE = Arrays.asList(
            "--add-exports", "--add-modules", "--add-opens", "--add-reads", "--enable-native-access");

    /**
     * The lowest limits for the memory of classes in MiB, also in refusal.go. Measured with Java 17, 21 and 25: the
     * agent needs up to 28 MiB, and up to 4 MiB of the compressed class space, however large the application is.
     */
    private static final long LOWEST_METASPACE = 256;
    private static final long LOWEST_CLASS_SPACE = 64;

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

    /** Refuses settings of another telemetry setup, and a security manager. */
    public static String refuseProperties(Properties system) {
        for (String key : system.stringPropertyNames()) {
            String refusal = refuseProperty(key, system.getProperty(key), null);
            if (refusal != null) return refusal;
        }
        return null;
    }

    private static String refuseProperty(String key, String value, String variable) {
        if (isOtelSetting(key)) return about(OTEL, key, variable);
        return key.equals("java.security.manager") && !value.equals("disallow") ? about(MANAGER, "", variable) : null;
    }

    private static boolean isOtelSetting(String key) {
        return key.toLowerCase(Locale.ROOT).replace('_', '.').replace('-', '.').startsWith("otel.");
    }

    /** Refuses environment variables that would change the agent. */
    public static String refuseVariables(Iterable<Map.Entry<String, String>> environment) {
        for (Map.Entry<String, String> variable : environment) {
            if (isOtelSetting(variable.getKey())) return about(OTEL, variable.getKey(), null);
        }
        return null;
    }

    /** Refuses options that the launch option would replace, because the application needs them. */
    public static String refuseLaunchVariable(Iterable<Map.Entry<String, String>> environment, Path launcher) {
        for (Map.Entry<String, String> variable : environment) {
            if (variable.getKey().equals(LAUNCH_VARIABLE) && !isLaunchOption(variable.getValue(), launcher)) return OPTIONS;
        }
        return null;
    }

    /**
     * Checks the options of a JVM, whatever their order. Only the launch option of this launcher is accepted as an
     * agent. The variable is null for options from the command line.
     */
    public static String refuseOptions(Iterable<String> options, Path launcher, String variable) {
        for (Iterator<String> rest = options.iterator(); rest.hasNext();) {
            String option = rest.next();
            if (isLaunchOption(option, launcher)) continue;
            String refusal = refuseOption(option, variable);
            if (refusal != null) return refusal;
            if (HARMLESS_WITH_VALUE.contains(option) && rest.hasNext()) rest.next();
        }
        return null;
    }

    /** java.plugin has the same rule for the command line, in launch.go. The cases in options.txt are for both. */
    static String refuseOption(String option, String variable) {
        if (option.startsWith("-D")) {
            String property = option.substring(2);
            String key = before(property, "=");
            return refuseProperty(key, property.substring(Math.min(key.length() + 1, property.length())), variable);
        }
        for (String agent : new String[] {AGENT_OPTION, "-agentpath:", "-agentlib:", "-Xrun"}) {
            if (!option.startsWith(agent)) continue;
            // What follows the file belongs to the agent and can be secret.
            String file = before(before(option.substring(agent.length()), "="), agent.equals("-Xrun") ? ":" : "=");
            String name = file.substring(file.lastIndexOf('/') + 1);
            boolean debugger = name.equals("jdwp") || name.equals("libjdwp.so");
            return about(debugger ? DEBUG : OTHER, debugger ? "" : name, variable);
        }
        String limit = before(option, "=");
        if (limit.equals("-XX:MaxMetaspaceSize") && !reaches(option, LOWEST_METASPACE)
                || limit.equals("-XX:CompressedClassSpaceSize") && !reaches(option, LOWEST_CLASS_SPACE)) {
            return about(CLASSES, limit, variable);
        }
        String name = optionName(option);
        if (option.startsWith("-X") || HARMLESS_OPTIONS.contains(name) || HARMLESS_WITH_VALUE.contains(name)) return null;
        return about(FLAG, option.startsWith("-") ? name : "", variable);
    }

    /** Says no for a size that Netdata does not know. */
    private static boolean reaches(String option, long mebibytes) {
        try {
            return Memory.bytes(option.substring(option.indexOf('=') + 1)) >= mebibytes << 20;
        } catch (NumberFormatException e) {
            return false;
        }
    }

    /** Leaves out the value, which can be private. */
    private static String optionName(String option) {
        return before(before(option, "="), ":");
    }

    private static String before(String text, String separator) {
        int end = text.indexOf(separator);
        return end < 0 ? text : text.substring(0, end);
    }

    /** Names what the word is about, unless the name has an unusual form. The variable can be null. */
    public static String about(String word, String name, String variable) {
        return word + " " + (name.matches("-{0,2}[A-Za-z0-9_][A-Za-z0-9._+:-]{0,63}") ? name : "-")
                + (variable == null ? "" : " " + variable);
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

    /** Checks the application in this file. */
    public static String refuseJar(Path file) throws IOException {
        if (!Files.isRegularFile(file)) return STACK;
        try (JarFile jar = new JarFile(file.toFile(), false)) {
            Manifest manifest = jar.getManifest();
            if (manifest == null) return STACK;
            Attributes attributes = manifest.getMainAttributes();
            String boot = attributes.getValue("Spring-Boot-Version");
            if (boot == null) return STACK;
            String[] line = supportedLine(boot);
            if (line == null) return version(BOOT, boot, lineOf(LINES[0][0]) + " " + lineOf(LINES[LINES.length - 1][0]));
            if (!isLaterPatch(boot, line[0])) return version(BOOT, boot, line[0]);
            if (!"org.springframework.boot.loader.launch.JarLauncher".equals(attributes.getValue("Main-Class"))
                    || attributes.getValue("Launcher-Agent-Class") != null) return STACK;
            for (int i = 0; i < LIBRARIES.length; i++) {
                String refusal = refuseLibrary(jar, LIBRARIES[i][0], LIBRARIES[i][1], line[i]);
                if (refusal != null) return refusal;
            }
            return null;
        }
    }

    private static String refuseLibrary(JarFile jar, String word, String name, String lowest) {
        String prefix = "BOOT-INF/lib/" + name + "-";
        String version = null;
        for (Enumeration<JarEntry> entries = jar.entries(); entries.hasMoreElements();) {
            String path = entries.nextElement().getName();
            // Spring Boot also has sibling artifacts such as spring-boot-autoconfigure.
            if (!path.startsWith(prefix) || !path.endsWith(".jar")
                    || word.equals(BOOT) && !Character.isDigit(path.charAt(prefix.length()))) continue;
            if (version != null) return word + " several";
            version = path.substring(prefix.length(), path.length() - ".jar".length());
        }
        if (version == null) return word + " none";
        return isLaterPatch(version, lowest) ? null : version(word, version, lowest);
    }

    private static String[] supportedLine(String boot) {
        for (String[] line : LINES) {
            if (boot.startsWith(lineOf(line[0]) + ".")) return line;
        }
        return null;
    }

    /** Returns the part of a release that all its patch releases share. */
    private static String lineOf(String release) {
        return release.substring(0, release.lastIndexOf('.'));
    }

    /** Says no for everything that is not a plain release, such as a snapshot. */
    private static boolean isLaterPatch(String version, String lowest) {
        return version.matches(RELEASE) && lineOf(version).equals(lineOf(lowest)) && patchOf(version) >= patchOf(lowest);
    }

    private static int patchOf(String release) {
        return Integer.parseInt(release.substring(release.lastIndexOf('.') + 1));
    }

    /** The JAR decides what its versions look like, so an unusual one is left out. */
    private static String version(String word, String version, String supported) {
        return version.matches("[0-9][0-9A-Za-z._+-]{0,39}") ? word + " " + version + " " + supported : word;
    }
}
