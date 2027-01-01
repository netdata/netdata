// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.start;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;

/**
 * Decides whether an application has room for the agent, so that no memory limit kills it later. The launcher
 * and the Attach client share it. It must run on Java 8, because the launcher does.
 *
 * <p>An answer is null when there is room. Otherwise it is M or H with the MiB that are missing below a limit
 * or on the host, or one of the words for what cannot be read. A thread name has room for seven characters of
 * it. refusal.go in java.plugin explains it.
 */
public final class Memory {
    /**
     * What a JVM with the agent needs outside its heap. Measured with Java 21, 150 clients or 20,000 more classes:
     * up to 412 MiB when the agent starts with the JVM, and up to 450 MiB after a load.
     */
    private static final long OUTSIDE_HEAP = 464L << 20;
    /**
     * What a running JVM can still need outside its heap after a load, although it already uses much there.
     * Measured in the same way: up to 188 MiB.
     */
    private static final long AFTER_LOAD = 256L << 20;
    /** The part of the agent in that. Measured: up to 155 MiB. */
    private static final long AGENT = 160L << 20;
    /**
     * The host needs room for only this much of the heap. Without -Xmx, the maximum is a quarter of the host,
     * whatever the application needs, and the host has other programs, too. A limit is meant for the
     * application, so all of the heap must fit below it.
     */
    private static final long HEAP_ON_HOST = 256L << 20;

    /** In MiB. A JVM uses a little more or less with every start. */
    private static final long RESERVE = 16;

    // What cannot be read: the memory of the host, the cgroup of the process and the files of a cgroup.
    private static final String MEMINFO = "MEMINFO";
    private static final String CGROUP = "CGROUP";
    private static final String MAX = "MAX";
    private static final String HIGH = "HIGH";
    private static final String CURRENT = "CURRENT";
    private static final String STAT = "STAT";

    private final Path proc;
    private final Path process;
    private final Path cgroups;

    /** The process is a number or "self". */
    public Memory(Path proc, String process, Path cgroups) {
        this.proc = proc;
        this.process = proc.resolve(process);
        this.cgroups = cgroups;
    }

    /**
     * Answers for a start of the process with this maximum heap. The process has just started or will end before.
     * The share is that of {@link #heapShare}.
     */
    public String refuseStart(long maximumHeap, double share) {
        // A process that already uses more than expected will do so after its next start, too, and then the agent
        // comes on top.
        return refuseStart(maximumHeap, share, AGENT);
    }

    /** Answers for the next start of a process that already has the agent. */
    public String refuseRestart(long maximumHeap, double share) {
        return refuseStart(maximumHeap, share, 0);
    }

    private String refuseStart(long maximumHeap, double share, long least) {
        long own = ownMemory();
        try {
            // A cgroup namespace of the application hides the limits above it.
            if (group().isEmpty()) return CGROUP;
            return refuse(Math.max(startNeed(maximumHeap, own), least),
                    Math.max(startNeed(Math.min(maximumHeap, HEAP_ON_HOST), own), least), maximumHeap, share);
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    /** Answers for a load into the running process, which has this much of its heap in memory. */
    public String refuseLoad(long maximumHeap, long residentHeap, double share) {
        long growth = maximumHeap - residentHeap;
        long outside = growthOutside(ownMemory() - residentHeap);
        try {
            return refuse(withTables(growth) + outside, withTables(Math.min(growth, HEAP_ON_HOST)) + outside,
                    maximumHeap, share);
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    /**
     * Answers for the same load without contact to the JVM, which alone knows how much of its heap is in memory.
     * It takes the least that the load can need. So a refusal is certain, but without one, the load can still be
     * refused.
     */
    public String refuseLoad(long maximumHeap, double share) {
        long own = ownMemory();
        long heap = own == 0 ? maximumHeap : Math.min(own, maximumHeap);
        long growth = maximumHeap - heap;
        try {
            // Less heap in memory means more need below a limit. The host counts only a part of the heap, so there
            // it can also mean less.
            return refuse(withTables(growth) + growthOutside(own - heap),
                    withTables(Math.min(growth, HEAP_ON_HOST)) + growthOutside(own), maximumHeap, share);
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    /**
     * Returns what a running JVM can still need outside its heap. An application that is still starting has most
     * of its classes and threads before it.
     */
    private static long growthOutside(long used) {
        return Math.max(OUTSIDE_HEAP - Math.max(used, 0), AFTER_LOAD);
    }

    /** Returns the share of a higher limit that Java takes for the heap, or 0 when an option sets its maximum. */
    public static double heapShare(Iterable<String> options) {
        for (String option : options) {
            if (option.startsWith("-Xmx") || option.startsWith("-XX:MaxHeapSize=") || option.startsWith("-XX:MaxRAM=")) {
                return 0;
            }
        }
        return defaultHeapShare(options);
    }

    /** Returns the share of the memory that Java takes for the heap when no option sets its maximum. */
    public static double defaultHeapShare(Iterable<String> options) {
        String percentage = "-XX:MaxRAMPercentage=";
        String fraction = "-XX:MaxRAMFraction=";
        double older = 0.25;
        double share = -1;
        for (String option : options) {
            if (option.startsWith(fraction)) older = 1 / Double.parseDouble(option.substring(fraction.length()));
            if (option.startsWith(percentage)) share = Double.parseDouble(option.substring(percentage.length())) / 100;
        }
        return share < 0 ? older : share; // The percentage wins, wherever it is.
    }

    /**
     * Reads the size in an option like the JVM, which also knows hexadecimal and larger numbers. Here they end with a
     * NumberFormatException.
     */
    public static long bytes(String size) {
        if (!size.matches("[0-9]+[kKmMgGtT]?")) throw new NumberFormatException();
        int digits = size.length() - 1;
        int shift = 10 * (1 + "kmgt".indexOf(Character.toLowerCase(size.charAt(digits))));
        long number = Long.parseLong(shift == 0 ? size : size.substring(0, digits));
        if (number > Long.MAX_VALUE >> shift) throw new NumberFormatException();
        return number << shift;
    }

    /** Returns the memory from which a JVM derives its maximum heap. */
    public long visible() throws IOException {
        Path limit = cgroups.resolve(group()).resolve("memory.max");
        return Math.min(number(proc.resolve("meminfo"), "MemTotal:", MEMINFO) << 10,
                Files.exists(limit) ? number(limit, MAX) : Long.MAX_VALUE);
    }

    /** What the process has counts for this start, or is free before the next one. */
    private static long startNeed(long heap, long own) {
        return withTables(heap) + OUTSIDE_HEAP - own;
    }

    /** The garbage collector has tables about the heap. Their size grows with it. */
    private static long withTables(long heap) {
        return heap + heap / 32;
    }

    /** Compares the need with the room below every limit, and the other need with the room of the host. */
    private String refuse(long need, long needOnHost, long maximumHeap, double share) throws IOException {
        Path own = cgroups.resolve(group());
        long lacking = need - freeBelowLimit(own);
        long missing = lacking;
        for (Path group = own; !group.equals(cgroups); ) {
            group = group.getParent();
            missing = Math.max(missing, need - freeBelowLimit(group));
        }
        // The larger heap counts below the limits of the other groups, too.
        if (lacking > 0) missing = raise(missing, maximumHeap, share, own);
        if (missing > 0) return "M" + mebibytes(missing);
        missing = needOnHost - (number(proc.resolve("meminfo"), "MemAvailable:", MEMINFO) << 10);
        return missing > 0 ? "H" + mebibytes(missing) : null;
    }

    /**
     * Returns by how much the limits must grow. Java derives the maximum heap from the limit of its own group, unless
     * an option sets it. Then a part of a higher limit goes to a larger heap.
     */
    private static long raise(long lacking, long maximumHeap, double share, Path group) throws IOException {
        long limit = number(group.resolve("memory.max"), MAX);
        if (share == 0 || limit == Long.MAX_VALUE) return lacking;
        double left = 1 - share * 33 / 32;
        if (left <= 0) return Long.MAX_VALUE;
        // Below a small limit, Java takes more than the share, so the heap does not grow at first.
        long unused = withTables(Math.max(maximumHeap - (long) (share * limit), 0));
        return Math.max(lacking, (long) ((lacking - unused) / left));
    }

    /** Adds a reserve, so that the number is enough for the next start, too. */
    private static long mebibytes(long bytes) {
        return Math.min((bytes - 1 >> 20) + 1 + RESERVE, 999_999);
    }

    /** Returns the cgroup v2 path without the first slash. Supported hosts have no other hierarchy. */
    private String group() throws IOException {
        String path = read(process.resolve("cgroup"), CGROUP);
        if (!path.startsWith("0::/") || path.contains("/..") || path.contains("\n")) throw new IOException(CGROUP);
        return path.substring(4);
    }

    private static long freeBelowLimit(Path group) throws IOException {
        Path maximum = group.resolve("memory.max");
        // The root has no limits, except in a namespace, and neither has a group without memory accounting.
        // Every group that is not hidden has the other file.
        if (!Files.exists(maximum) && Files.exists(group.resolve("cgroup.controllers"))) return Long.MAX_VALUE;
        // Above memory.high, the kernel slows the application down until it hardly runs.
        long limit = Math.min(number(maximum, MAX), number(group.resolve("memory.high"), HIGH));
        if (limit == Long.MAX_VALUE) return limit;
        // The kernel drops old file pages before it kills anything.
        long droppable = number(group.resolve("memory.stat"), "inactive_file", STAT);
        return limit - number(group.resolve("memory.current"), CURRENT) + droppable;
    }

    /** Returns what the process has in memory apart from files, or 0 when that is not known. */
    private long ownMemory() {
        Path summary = process.resolve("smaps_rollup");
        try {
            return number(summary, "Pss_Anon:", "") + number(summary, "Pss_Shmem:", "") << 10;
        } catch (IOException e) {
            return 0;
        }
    }

    private static long number(Path file, String word) throws IOException {
        return parse(read(file, word), word);
    }

    /** Reads a file that has one name and its value in each line. */
    private static long number(Path file, String name, String word) throws IOException {
        for (String line : read(file, word).split("\n")) {
            String[] fields = line.split(" +");
            if (fields.length > 1 && fields[0].equals(name)) return parse(fields[1], word);
        }
        throw new IOException(word);
    }

    private static long parse(String value, String word) throws IOException {
        try {
            return value.equals("max") ? Long.MAX_VALUE : Long.parseLong(value);
        } catch (NumberFormatException e) {
            throw new IOException(word);
        }
    }

    /** The message of the exception is the answer. */
    private static String read(Path file, String word) throws IOException {
        try {
            return new String(Files.readAllBytes(file), StandardCharsets.UTF_8).trim();
        } catch (IOException | RuntimeException e) {
            throw new IOException(word);
        }
    }
}
