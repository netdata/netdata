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
     * What a running JVM can still need outside its heap after a load. Measured with Java 21: up to 188 MiB,
     * with 150 clients or 20,000 more classes. This includes the first requests of an application that has
     * just started.
     */
    private static final long AFTER_LOAD = 256L << 20;
    /** What a JVM with the agent needs outside its heap. Measured in the same way: up to 412 MiB. */
    private static final long OUTSIDE_HEAP = 448L << 20;
    /**
     * The host needs room for only this much of the heap. Without -Xmx, the maximum is a quarter of the host,
     * whatever the application needs, and the host has other programs, too. A limit is meant for the
     * application, so all of the heap must fit below it.
     */
    private static final long HEAP_ON_HOST = 256L << 20;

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

    /** Answers for a start of the process with this maximum heap. The process has just started or will end before. */
    public String refuseStart(long maximumHeap) {
        long own = ownMemory();
        try {
            // A cgroup namespace of the application hides the limits above it.
            if (group().isEmpty()) return CGROUP;
            return refuse(startNeed(maximumHeap, own), startNeed(Math.min(maximumHeap, HEAP_ON_HOST), own));
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    /** Answers for a load into the running process, whose heap can still grow by this much. */
    public String refuseLoad(long heapGrowth) {
        try {
            return refuse(withTables(heapGrowth) + AFTER_LOAD,
                    withTables(Math.min(heapGrowth, HEAP_ON_HOST)) + AFTER_LOAD);
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    /** Returns the memory from which a JVM derives its maximum heap. */
    public long visible() throws IOException {
        Path limit = cgroups.resolve(group()).resolve("memory.max");
        return Math.min(number(proc.resolve("meminfo"), "MemTotal:", MEMINFO) << 10,
                Files.exists(limit) ? number(limit, MAX) : Long.MAX_VALUE);
    }

    /** A process that needs more outside its heap than usual will also need that after its next start. */
    private static long startNeed(long heap, long own) {
        return Math.max(withTables(heap) + OUTSIDE_HEAP - own, AFTER_LOAD);
    }

    /** The garbage collector has tables about the heap. Their size grows with it. */
    private static long withTables(long heap) {
        return heap + heap / 32;
    }

    private String refuse(long need, long needOnHost) throws IOException {
        long missing = need - freeBelowLimits();
        if (missing > 0) return "M" + mebibytes(missing);
        missing = needOnHost - (number(proc.resolve("meminfo"), "MemAvailable:", MEMINFO) << 10);
        return missing > 0 ? "H" + mebibytes(missing) : null;
    }

    private static long mebibytes(long bytes) {
        return Math.min((bytes + (1 << 20) - 1) >> 20, 999_999);
    }

    /** Returns the cgroup v2 path without the first slash. Supported hosts have no other hierarchy. */
    private String group() throws IOException {
        String path = read(process.resolve("cgroup"), CGROUP);
        if (!path.startsWith("0::/") || path.contains("/..") || path.contains("\n")) throw new IOException(CGROUP);
        return path.substring(4);
    }

    /** Checks every group around the process. */
    private long freeBelowLimits() throws IOException {
        long free = Long.MAX_VALUE;
        for (Path group = cgroups.resolve(group()); ; group = group.getParent()) {
            free = Math.min(free, freeBelowLimit(group));
            if (group.equals(cgroups)) return free;
        }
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
