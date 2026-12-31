// SPDX-License-Identifier: GPL-3.0-or-later

import com.sun.tools.attach.VirtualMachine;
import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.StringReader;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.NoSuchFileException;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.Properties;
import java.util.function.Predicate;
import java.util.regex.MatchResult;
import java.util.regex.Pattern;
import java.util.stream.Stream;
import org.netdata.start.Eligibility;
import org.netdata.start.Memory;
import sun.tools.attach.HotSpotVirtualMachine;

/** Runs only as the target user. Policy and identity grants come from the supervisor. */
public final class NetdataAttach {
    /** The application can start with the launch option. */
    private static final String READY = "READY";
    /** The application has started with the launch option. */
    private static final String PRESENT = "PRESENT";
    /** With the launch option, the application would not start on this runtime. */
    private static final String INSTRUMENT = "INSTRUMENT";
    /**
     * The JVM writes a class data archive. With the launch option it would not start. After a load, the
     * archive can contain changed classes, which break the next start without the agent. The name of the option
     * follows.
     */
    private static final String ARCHIVE = "ARCHIVE";
    /** A variable has an option that rules out a load. Its name follows. java.plugin checks the command line. */
    private static final String ATTACH = "ATTACH";
    private static final String BLOCKED = "BLOCKED";

    private static final String LAUNCHER = "netdata-java-start.jar";

    /** What java.plugin wants to know about a process. */
    enum Question {
        /** Can the application start with the launch option? */
        START,
        /** The same for an application that has the agent of Netdata from a load while it ran. */
        RESTART,
        /** Can the agent be loaded into the running JVM? */
        LOAD
    }

    // The last two name files that can contain such options. With the agent, Java 25 does not start with
    // -XX:AOTMode=on. The other AOT options and -Xshare:on are refused as a precaution.
    private static final Pattern ARCHIVE_OPTION = Pattern.compile("-Xshare:(dump|on)|-XX:([+]?AOT|ArchiveClassesAtExit"
            + "|[+](AutoCreateSharedArchive|RecordDynamicDumpInfo|DumpSharedSpaces|DynamicDumpSharedSpaces)"
            + "|Flags|VMOptionsFile).*");

    private static final List<String> NO_LOAD_OPTIONS =
            List.of("-XX:+DisableAttachMechanism", "-XX:-EnableDynamicAgentLoading");

    /** Java takes at least about this much, although a quarter of the memory can be less. */
    private static final long SMALLEST_DEFAULT_HEAP = 124L << 20;
    private static final Pattern HEAP_ADDRESS = Pattern.compile("\\[0x([0-9a-f]+)");
    private static final Pattern MAPPING = Pattern.compile("([0-9a-f]+)-([0-9a-f]+) .*");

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

    /** Parses the environment of a process. Its values can be secrets, so never print or keep them. */
    static List<Map.Entry<String, String>> parseEnvironment(String environment) throws IOException {
        List<Map.Entry<String, String>> variables = new ArrayList<>();
        for (int start = 0; start < environment.length();) {
            int end = environment.indexOf('\0', start);
            if (end < 0) throw new IOException();
            int separator = environment.indexOf('=', start);
            if (separator <= start || separator >= end) throw new IOException();
            variables.add(Map.entry(
                    environment.substring(start, separator), environment.substring(separator + 1, end)));
            start = end + 1;
        }
        return variables;
    }

    private static List<Map.Entry<String, String>> environment(Path proc) throws IOException {
        return parseEnvironment(readBounded(proc.resolve("environ"), 8 * 1024 * 1024));
    }

    private static List<String> commandLine(Path proc) throws IOException {
        return Arrays.asList(readBounded(proc.resolve("cmdline"), 64 * 1024).split("\u0000"));
    }

    /** The path that follows -jar, and the open file. */
    private record Application(String path, Path file) {}

    // Inspect an open JAR, not just a pathname that could have been replaced
    // since launch. Application arguments following -jar are never interpreted.
    private static Application application(Path proc) throws IOException {
        List<String> argv = commandLine(proc);
        for (int i = 1; i + 1 < argv.size(); i++) {
            if (!argv.get(i).equals("-jar")) continue;
            String launch = argv.get(i + 1);
            Path jar = launch.startsWith("/") ? proc.resolve("root" + launch) : proc.resolve("cwd").resolve(launch);
            try (Stream<Path> descriptors = Files.list(proc.resolve("fd"))) {
                for (var it = descriptors.iterator(); it.hasNext();) {
                    Path fd = it.next();
                    try {
                        if (Files.isSameFile(jar, fd)) return new Application(launch, fd);
                    } catch (IOException ignored) {
                        // An unrelated descriptor may have closed.
                    }
                }
            }
        }
        return null;
    }

    private static String refuseApplication(Application application) throws IOException {
        return application == null ? Eligibility.STACK : Eligibility.refuseJar(application.file());
    }

    private static boolean maps(Path proc, Predicate<String> library) throws IOException {
        try (Stream<String> maps = Files.lines(proc.resolve("maps"))) {
            return maps.anyMatch(library);
        }
    }

    private static boolean hasDebugger(String mapping) {
        return mapping.contains("/libjdwp.so");
    }

    // A dynamically installed Java agent need not leave a launch option
    // or set a version property. Treat an existing instrumentation VM as owned.
    private static boolean hasAgent(String mapping) {
        return mapping.contains("/libinstrument.so") || hasDebugger(mapping);
    }

    /** Checks what has been loaded into the process, whatever its options say. An agent of Netdata has one library. */
    private static String refuseLoaded(Path proc, boolean own) throws IOException {
        if (maps(proc, NetdataAttach::hasDebugger)) return Eligibility.about(Eligibility.DEBUG, "", null);
        return !own && maps(proc, NetdataAttach::hasAgent) ? Eligibility.about(Eligibility.OTHER, "", null) : null;
    }

    /** Reads what the runtime says about itself in its release file. A runtime made by jlink names no vendor. */
    static boolean supportedRuntime(String release) throws IOException {
        Properties runtime = new Properties();
        runtime.load(new StringReader(release));
        String version = runtime.getProperty("JAVA_VERSION", "").replace("\"", "").split("[^0-9]", 2)[0];
        String vendor = runtime.getProperty("IMPLEMENTOR");
        return Eligibility.supportedVersion(version)
                && (vendor == null || Eligibility.supportedVendor(vendor.replace("\"", ""), version));
    }

    private static List<Source> sources(Path proc) throws IOException {
        List<String> arguments = commandLine(proc);
        return sources(arguments.subList(1, arguments.indexOf("-jar")), environment(proc));
    }

    /** Java options from one place: a variable, or null for the command line. */
    record Source(String variable, List<String> options) {}

    /**
     * Returns the places in the order in which the JVM applies them. The last value of an option wins, wherever it is,
     * so a check that depends on a value needs all of them in this order.
     */
    static List<Source> sources(List<String> commandLine, List<Map.Entry<String, String>> environment) {
        return List.of(source("JAVA_TOOL_OPTIONS", environment), source(Eligibility.LAUNCH_VARIABLE, environment),
                new Source(null, commandLine), source("_JAVA_OPTIONS", environment));
    }

    private static Source source(String variable, List<Map.Entry<String, String>> environment) {
        List<String> options = new ArrayList<>();
        boolean found = false;
        for (var entry : environment) {
            if (!entry.getKey().equals(variable)) continue;
            // The JVM reads only one of two. Which one is not worth a guess, so an unknown option refuses both.
            if (found) options.add("");
            options.addAll(split(entry.getValue()));
            found = true;
        }
        return new Source(variable, options);
    }

    /**
     * Splits the value of a variable like the JVM: at the white space of C, except in single or double quotes. No
     * JVM starts with a missing quote. Then there is an empty option, which Netdata does not know.
     */
    static List<String> split(String value) {
        List<String> options = new ArrayList<>();
        StringBuilder option = null;
        char quote = 0;
        for (char c : value.toCharArray()) {
            if (quote == 0 && " \t\n\u000b\f\r".indexOf(c) >= 0) {
                if (option != null) options.add(option.toString());
                option = null;
                continue;
            }
            if (option == null) option = new StringBuilder();
            if (quote == 0 && (c == '\'' || c == '"')) quote = c;
            else if (c == quote) quote = 0;
            else option.append(c);
        }
        if (option != null) options.add(option.toString());
        if (quote != 0) options.add("");
        return options;
    }

    /** Returns the options of the JVM from all places, in the order in which it applies them. */
    static List<String> options(List<Source> sources) {
        return sources.stream().flatMap(source -> source.options().stream()).toList();
    }

    /**
     * Returns why the configuration of the application rules out the agent, or null.
     */
    static String refuseConfiguration(List<Source> sources, List<Map.Entry<String, String>> environment, Path launcher,
                                      Question question) {
        String refusal = Eligibility.refuseVariables(environment);
        if (refusal != null) return refusal;
        for (Source source : sources) {
            refusal = Eligibility.refuseOptions(source.options(), launcher, source.variable());
            if (refusal == null) refusal = refuseOption(source, ARCHIVE, ARCHIVE_OPTION.asMatchPredicate());
            if (refusal == null && question == Question.LOAD) refusal = refuseOption(source, ATTACH, NO_LOAD_OPTIONS::contains);
            if (refusal != null) return refusal;
        }
        return question == Question.LOAD ? null : Eligibility.refuseLaunchVariable(environment, launcher);
    }

    private static String refuseOption(Source source, String word, Predicate<String> refused) {
        return source.options().stream().filter(refused).findFirst()
                .map(option -> Eligibility.about(word, option.split("=", 2)[0], source.variable())).orElse(null);
    }

    /**
     * Answers the question as far as it does not depend on memory. It only reads files. The launcher cannot protect
     * an application from a JVM that does not start with the launch option, so this must find these cases. The
     * supervisor has checked that the application can see the launcher.
     */
    static String examine(Path proc, Path launcher, Question question) throws IOException {
        // The application comes first. For an unsupported one, a change of anything else would be in vain.
        String refusal = refuseApplication(application(proc));
        if (refusal != null) return refusal;
        Path java = Files.readSymbolicLink(proc.resolve("exe"));
        Path home = proc.resolve("root" + java.getParent().getParent());
        try {
            if (!supportedRuntime(readBounded(home.resolve("release"), 64 * 1024))) return Eligibility.JDK;
        } catch (NoSuchFileException e) {
            if (question != Question.LOAD) return Eligibility.JDK; // The version is unknown. A load asks the JVM.
        }
        if (!Files.isRegularFile(home.resolve("lib/libinstrument.so"))) return INSTRUMENT;
        List<Source> sources = sources(proc);
        refusal = refuseConfiguration(sources, environment(proc), launcher, question);
        if (refusal != null) return refusal;
        boolean present = options(sources).stream().anyMatch(option -> Eligibility.isLaunchOption(option, launcher));
        refusal = refuseLoaded(proc, present || question == Question.RESTART);
        if (refusal != null) return refusal;
        return present && question != Question.RESTART ? PRESENT : READY;
    }

    /** Returns the maximum heap that Java chooses with these options and this much memory. */
    static long maximumHeap(List<String> options, long memory) {
        String maximum = lastValue(options, "-Xmx", "-XX:MaxHeapSize=");
        if (maximum != null) return bytes(maximum);
        String assumed = lastValue(options, "-XX:MaxRAM=");
        long share = (long) ((assumed == null ? memory : bytes(assumed)) * Memory.defaultHeapShare(options));
        String initial = lastValue(options, "-Xms", "-XX:InitialHeapSize=");
        return Math.max(Math.max(share, SMALLEST_DEFAULT_HEAP), initial == null ? 0 : bytes(initial));
    }

    private static String lastValue(List<String> options, String... names) {
        String value = null;
        for (String option : options) {
            for (String name : names) {
                if (option.startsWith(name)) value = option.substring(name.length());
            }
        }
        return value;
    }

    private static long bytes(String size) {
        int shift = 10 * (1 + "kmgt".indexOf(Character.toLowerCase(size.charAt(size.length() - 1))));
        return Long.parseLong(shift == 0 ? size : size.substring(0, size.length() - 1)) << shift;
    }

    /** Returns how much of this heap is in memory, or 0 when the JVM does not tell its address. */
    static long residentHeap(String heapInfo, Stream<String> smaps, long maximum) {
        long start = HEAP_ADDRESS.matcher(heapInfo).results().map(MatchResult::group)
                .mapToLong(address -> Long.parseLong(address.substring(3), 16)).min().orElse(0);
        if (start == 0) return 0;
        long resident = 0;
        long outside = 0;
        boolean inHeap = false;
        for (String line : (Iterable<String>) smaps::iterator) {
            var mapping = MAPPING.matcher(line);
            if (mapping.matches()) {
                long from = Long.parseUnsignedLong(mapping.group(1), 16);
                long to = Long.parseUnsignedLong(mapping.group(2), 16);
                long overlap = Math.min(to, start + maximum) - Math.max(from, start);
                inHeap = from >= 0 && overlap > 0;
                outside = to - from - overlap;
            } else if (inHeap && line.startsWith("Rss:")) {
                // In a mapping that is not only heap, the other part can be the one in memory.
                resident += Math.max((Long.parseLong(line.replaceAll("[^0-9]", "")) << 10) - outside, 0);
            }
        }
        return Math.min(resident, maximum);
    }

    private static String reply(InputStream reply) throws IOException {
        try (reply) {
            return new String(reply.readNBytes(64 * 1024), StandardCharsets.UTF_8);
        }
    }

    private static Memory memory(String pid) {
        return new Memory(Path.of("/proc"), pid, Path.of("/sys/fs/cgroup"));
    }

    /** Answers like the launcher at the next start, or as far as possible like a load into the running JVM. */
    static String examineMemory(Path process, Memory memory, Question question) throws IOException {
        List<String> options = options(sources(process));
        long visible;
        try {
            visible = memory.visible();
        } catch (IOException e) {
            return e.getMessage(); // The word for what cannot be read.
        }
        long maximum = maximumHeap(options, visible);
        double share = Memory.heapShare(options);
        String refusal = switch (question) {
            case START -> memory.refuseStart(maximum, share);
            case RESTART -> memory.refuseRestart(maximum, share);
            case LOAD -> memory.refuseLoad(maximum, share);
        };
        return refusal == null ? READY : refusal;
    }

    private static String examineLoad(HotSpotVirtualMachine vm, String pid) throws IOException {
        Path proc = Path.of("/proc", pid);
        long maximum = Long.parseLong(reply(vm.printFlag("MaxHeapSize")).trim().split("=")[1]);
        long resident;
        try (Stream<String> smaps = Files.lines(proc.resolve("smaps"))) {
            resident = residentHeap(reply(vm.executeJCmd("GC.heap_info")), smaps, maximum);
        }
        return memory(pid).refuseLoad(maximum, resident, Memory.heapShare(options(sources(proc))));
    }

    private static void requestGrant(BufferedReader in, String stage) throws IOException {
        System.out.println(stage);
        System.out.flush();
        if (!stage.equals(in.readLine())) throw new IOException();
    }

    private static String attach(String pid, String agent, String config) {
        String outcome = BLOCKED;
        try {
            String options = agentOptions(agent, config);
            Path proc = Path.of("/proc", pid);
            Path launcher = Path.of(agent).resolveSibling(LAUNCHER);
            String refusal = examine(proc, launcher, Question.LOAD);
            if (!refusal.equals(READY)) return refusal;
            String launch = application(proc).path();
            var in = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.US_ASCII));
            requestGrant(in, "CONTACT");
            VirtualMachine vm = VirtualMachine.attach(pid);
            try {
                Properties system = vm.getSystemProperties();
                if (!Eligibility.supportedJVM(system)) return Eligibility.JDK;
                refusal = Eligibility.refuseProperties(system);
                if (refusal != null) return refusal;
                // Nothing of the process may have changed since the first check.
                refusal = examine(proc, launcher, Question.LOAD);
                if (!refusal.equals(READY)) return refusal;
                if (!launch.equals(system.getProperty("java.class.path"))
                        || !launch.equals(application(proc).path())) return Eligibility.STACK;
                refusal = examineLoad((HotSpotVirtualMachine) vm, pid);
                if (refusal != null) return refusal;
                requestGrant(in, "LOAD");
                outcome = "UNKNOWN";
                vm.loadAgent(agent, options);
                outcome = "ACK";
            } finally {
                vm.detach();
            }
        } catch (Throwable ignored) {
            // Diagnostics may contain target-controlled data or configuration.
        }
        return outcome;
    }

    /**
     * Takes "attach", a process, the agent and its settings, or the name of a question, a process and the launcher.
     */
    public static void main(String[] args) {
        String outcome = BLOCKED;
        try {
            for (int i = 2; i < args.length; i++) {
                if (!args[i].matches("/[A-Za-z0-9._/-]+")) throw new IllegalArgumentException();
            }
            if (!args[1].matches("[1-9][0-9]*")) throw new IllegalArgumentException();
            if (args[0].equals("attach") && args.length == 4) {
                outcome = attach(args[1], args[2], args[3]);
            } else if (args.length == 3) {
                Question question = Question.valueOf(args[0]);
                Path process = Path.of("/proc", args[1]);
                String launch = examine(process, Path.of(args[2]), question);
                // An error in the second part must not look like a success.
                outcome = launch.equals(READY) ? examineMemory(process, memory(args[1]), question) : launch;
            }
        } catch (Throwable ignored) {
            // As above.
        }
        System.out.println(outcome);
    }
}
