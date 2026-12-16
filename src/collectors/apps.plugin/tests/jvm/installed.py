# SPDX-License-Identifier: GPL-3.0-or-later
"""Check that the installed plugin and sibling reader publish data for this HotSpot process."""

import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
from contextlib import contextmanager


@contextmanager
def child(*args, **kwargs):
    with subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, **kwargs) as proc:
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.terminate()
            try:
                proc.communicate(timeout=3)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.communicate()


def check(plugin, jvm):
    # Match the fixture's birth time to its own chart key even if other JVMs are running.
    stat = Path(f"/proc/{jvm.pid}/stat").read_text().rsplit(")", 1)[1].split()
    started = int(stat[19]) * 1000 // os.sysconf("SC_CLK_TCK")
    starts, heaps = set(), set()
    chart = None
    for line in plugin.stdout:
        if line.startswith(b"BEGIN "):
            chart = re.fullmatch(rb"BEGIN jvm\.([psd][0-9a-f]{32})_(process_start_time|heap_used)\n", line)
        elif chart and line.startswith(b"SET "):
            key, metric = chart.groups()
            if metric == b"process_start_time" and line == f"SET started = {started}\n".encode():
                starts.add(key)
            if metric == b"heap_used" and re.fullmatch(rb"SET estimated = [1-9][0-9]*\n", line):
                heaps.add(key)
        elif line.startswith(b"END "):
            if starts & heaps and jvm.poll() is None:
                print("Installed JVM reader published heap use for the test JVM")
                return
            chart = None
    raise RuntimeError("apps.plugin exited before publishing the test JVM")


if __name__ == "__main__":
    if not os.getuid() or not os.getgid():
        raise SystemExit("Run the installed JVM test as a non-root user")
    with tempfile.TemporaryDirectory() as work:
        source = Path(__file__).with_name("Reference.java")
        java, javac = shutil.which("java"), shutil.which("javac")
        if not java or not javac:
            raise SystemExit("The installed JVM test requires a JDK")
        subprocess.run([javac, "-d", work, source], check=True)
        with child(java, "-Xmx192m", "-cp", work, "Reference") as jvm:
            if not jvm.stdout.readline():
                raise RuntimeError("HotSpot fixture failed to start")
            env = dict(os.environ, NETDATA_APPS_JVM="yes", NETDATA_USER_CONFIG_DIR=work, NETDATA_RUN_DIR=work)
            with child(sys.argv[1], "1", env=env) as plugin:
                check(plugin, jvm)
