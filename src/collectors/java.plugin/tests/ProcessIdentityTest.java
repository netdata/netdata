// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.javaagent;

import java.nio.file.Files;
import java.nio.file.Path;

/** Standalone checks using the pinned extension build's compile classpath. */
public final class ProcessIdentityTest {
    private static void require(boolean condition) {
        if (!condition) throw new AssertionError();
    }

    private static void testProcessId() throws Exception {
        String fields = " S 1 42 42 0 -1 4194304 5 0 0 0 1 2 0 0 20 0 30 0 987654 4096 100";
        for (String command : new String[] {"java", "a b", "x) S 1 2 (y", ")", ""}) {
            require(ProcessIdentity.processId("42 (" + command + ")" + fields).equals("42:987654"));
        }
        String own = ProcessIdentity.processId(Files.readString(Path.of("/proc/self/stat")));
        require(own.matches(ProcessHandle.current().pid() + ":[1-9][0-9]*"));
    }

    private static void testNamedThread() throws Exception {
        ProcessIdentity.startNamedThread();
        Thread thread = Thread.getAllStackTraces().keySet().stream()
                .filter(other -> other.getName().equals(ProcessIdentity.THREAD)).findAny().orElseThrow();
        require(thread.isDaemon() && thread.getContextClassLoader() == null);
        try (var tasks = Files.list(Path.of("/proc/self/task"))) {
            require(tasks.anyMatch(task -> {
                try {
                    return Files.readString(task.resolve("comm")).equals(ProcessIdentity.THREAD + "\n");
                } catch (java.io.IOException exited) {
                    return false;
                }
            }));
        }
    }

    /** The thread must sleep again, or it would use a full core of the application. */
    private static void testInterruptedThread() throws Exception {
        Thread thread = Thread.getAllStackTraces().keySet().stream()
                .filter(other -> other.getName().equals(ProcessIdentity.THREAD)).findAny().orElseThrow();
        thread.interrupt();
        for (int i = 0; i < 500 && (thread.isInterrupted() || thread.getState() != Thread.State.WAITING); i++) {
            Thread.sleep(10);
        }
        require(!thread.isInterrupted() && thread.getState() == Thread.State.WAITING);
    }

    public static void main(String[] args) throws Exception {
        testProcessId();
        testNamedThread();
        testInterruptedThread();
    }
}
