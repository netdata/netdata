// SPDX-License-Identifier: GPL-3.0-or-later

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.lang.management.*;
import java.util.List;
import java.util.concurrent.CountDownLatch;

// Java 8-compatible in-process oracle. Each PerfData read is bracketed by two samples.
public final class Reference {
    private static volatile byte[] scratch;
    private static byte[][] held;
    private static final Thread[] workers = new Thread[5];
    private static final CountDownLatch started = new CountDownLatch(workers.length);
    private static final CountDownLatch release = new CountDownLatch(1);
    private static final ThreadMXBean threads = ManagementFactory.getThreadMXBean();
    private static final MemoryMXBean memory = ManagementFactory.getMemoryMXBean();
    private static final ClassLoadingMXBean classes = ManagementFactory.getClassLoadingMXBean();
    private static final List<GarbageCollectorMXBean> collectors = ManagementFactory.getGarbageCollectorMXBeans();

    private static void load() throws InterruptedException {
        for (int i = 0; i < workers.length; i++) {
            workers[i] = new Thread(() -> {
                started.countDown();
                try {
                    release.await();
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            });
            workers[i].start();
        }
        started.await();
        held = new byte[512][];
        for (int i = 0; i < held.length; i++) held[i] = new byte[65536];
        for (int i = 0; i < 2048; i++) scratch = new byte[131072];
        scratch = null;
        // Paired diagnostic control. Allocate exactly the same bytes, then drop the strong reference.
        if (Boolean.getBoolean("discard")) held = null;
    }

    private static long events(String... names) {
        for (GarbageCollectorMXBean gc : collectors)
            for (String name : names)
                if (name.equals(gc.getName())) return gc.getCollectionCount();
        return -1;
    }

    private static void sample() {
        long young = events("Copy", "PS Scavenge", "G1 Young Generation");
        long full = events("MarkSweepCompact", "PS MarkSweep", "G1 Old Generation");
        long concurrent = events("G1 Concurrent GC");
        System.out.println(threads.getThreadCount() + " " + classes.getTotalLoadedClassCount() + " "
                + memory.getHeapMemoryUsage().getUsed() + " " + young + " " + full + " " + concurrent);
    }

    public static void main(String[] args) throws Exception {
        BufferedReader in = new BufferedReader(new InputStreamReader(System.in));
        sample();
        for (String command; (command = in.readLine()) != null;) {
            switch (command) {
                case "sample": sample(); continue;
                case "base": break;
                case "load": load(); break;
                case "release":
                    release.countDown();
                    for (Thread t : workers) t.join();
                    held = null;
                    break;
                default: throw new IllegalStateException("unknown command");
            }
            System.gc();
            Thread.sleep(800);
            System.out.println("ready");
        }
    }
}
