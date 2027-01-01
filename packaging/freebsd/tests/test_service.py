# SPDX-License-Identifier: GPL-3.0-or-later
"""Run the rc stop function with simulated processes, signals and FreeBSD pwait."""

import subprocess
import tempfile
import unittest
from pathlib import Path

FILES = Path(__file__).resolve().parents[1] / "overlay/files"


class ServiceTest(unittest.TestCase):
    def stop(self, waits, timeout="6", children=""):
        template = (FILES / "netdata.in").read_text()
        stop = template[template.index("stop_cmd() {"):template.index("stop_postcmd() {")]
        script = """
        exec 3>&1
        check_pidfile() { echo agent; }
        pgrep() { echo "$children"; }
        warn() { echo "$*" >&2; }
        kill() {
            # The exited collector's PID now belongs to a different process.
            if [ "$1" = -0 ]; then return 0; fi
            echo "signal $*"
        }
        pwait() {
            echo "wait $*" >&3
            if [ "$1" = -p ]; then
                if [ "${waits%% *}" = 124 ]; then echo agent; fi
                return "${waits%% *}"
            fi
            return "${waits#* }"
        }
        """ + stop + "\nstop_cmd\n"
        return subprocess.run(
            ["/bin/sh", "-c", script], capture_output=True, text=True, timeout=3,
            env={"PATH": "/nonexistent", "waits": waits, "netdata_stop_maxwait": timeout, "children": children},
        )

    def test_graceful_stop(self):
        result = self.stop("0")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("signal -TERM agent", result.stdout)
        self.assertNotIn("-KILL", result.stdout)

    def test_forced_stop_waits_only_for_survivors(self):
        result = self.stop("124 0", children="collector")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("signal -TERM agent collector", result.stdout)
        self.assertIn("wait -p -t 6 agent collector", result.stdout)
        self.assertIn("signal -KILL agent\nwait -t 5 agent\n", result.stdout)

    def test_forced_stop_timeout_fails(self):
        result = self.stop("124 124")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("wait -t 5 agent", result.stdout)

    def test_wait_error_does_not_escalate(self):
        result = self.stop("71")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("-KILL", result.stdout)

    def test_invalid_or_unbounded_wait_rejected_before_signalling(self):
        for timeout in ("", "0", "00", "-1", "2s", "100000001"):
            with self.subTest(timeout=timeout):
                result = self.stop("0", timeout)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("signal", result.stdout)

    def test_upgrade_does_not_start_after_failed_stop(self):
        with tempfile.TemporaryDirectory() as tmp:
            prefix = Path(tmp)
            (prefix / "sbin").mkdir()
            for name, body in (
                ("pkg-static", 'if [ "$2" = HANDLE_RC_SCRIPTS ]; then echo no; else echo yes; fi'),
                ("netdata", "echo 'netdata v2.13.1'"),
                ("service", """
                    echo "$2" >> calls
                    case "$2" in
                        onestatus) echo "netdata is running as pid 42." ;;
                        onestop) exit 1 ;;
                        *) exit 2 ;;
                    esac
                """),
            ):
                fake = prefix / "sbin" / name
                fake.write_text("#!/bin/sh\n" + body + "\n")
                fake.chmod(0o700)
            helper = (FILES / "pkg-upgrade.in").read_text().replace("%%PREFIX%%", tmp)
            helper = helper.replace("export PATH=/sbin:/bin:/usr/sbin:/usr/bin:", "export PATH=")
            result = subprocess.run(["/bin/sh", "-c", helper], cwd=tmp, capture_output=True, timeout=3)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual((prefix / "calls").read_text().splitlines(), ["onestatus", "onestop"])
