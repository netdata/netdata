#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Check Linux TCP measurements on real detailed and grouped network-connections rows."""

import argparse
from contextlib import ExitStack
import errno
import json
import os
from pathlib import Path
import socket
import subprocess  # nosec B404
import tempfile
import unittest


FIELDS = ("RTT", "RecvRTT", "Retrans")


class TCPInfo(unittest.TestCase):
    def table(self, mode):
        with tempfile.TemporaryDirectory() as run_dir:
            # Run the selected binary directly with a private empty lookup directory.
            result = subprocess.run(  # nosec B603
                [PLUGIN, "--test", f"network-connections sockets:{mode}"],
                env=dict(os.environ, NETDATA_RUN_DIR=run_dir),
                input="{}", text=True, capture_output=True, check=True, timeout=30,
            )
        table = json.loads(result.stdout)
        self.assertEqual(table["status"], 200)
        columns = table["columns"]
        keys = sorted(columns, key=lambda k: columns[k]["index"])
        rows = [dict(zip(keys, row, strict=True)) for row in table["data"]]
        for field in FIELDS:
            values = [row[field] for row in rows if row[field] is not None]
            self.assertEqual(columns[field].get("max"), max(values, default=None), field)
        return rows

    def check_sockets(self, family, address):
        with ExitStack() as stack:
            listener = stack.enter_context(socket.socket(family))
            listener.bind((address, 0))
            listener.listen(2)
            listener.settimeout(3)
            udp = stack.enter_context(socket.socket(family, socket.SOCK_DGRAM))
            udp.bind((address, 0))
            for _ in range(2):
                client = stack.enter_context(socket.socket(family))
                client.settimeout(3)
                client.connect(listener.getsockname())
                server, _ = listener.accept()
                stack.enter_context(server)

            for mode in ("detailed", "aggregated"):
                with self.subTest(mode=mode):
                    rows = self.table(mode)
                    tcp = [r for r in rows if r["Protocol"].startswith("tcp")
                           and r["ServerPort"] == listener.getsockname()[1] and r["PID"] == os.getpid()]
                    datagrams = [r for r in rows if r["Protocol"].startswith("udp")
                                 and r["ServerPort"] == udp.getsockname()[1] and r["PID"] == os.getpid()]
                    waiting = [r for r in tcp if r["State"] == "listen"]
                    connected = [r for r in tcp if r["State"] == "established"]
                    self.assertEqual(len(datagrams), 1)
                    self.assertEqual(len(waiting), 1)
                    self.assertEqual([r["Count"] for r in connected], [1] * 4 if mode == "detailed" else [2, 2])
                    for row in datagrams + waiting + (connected if PROCFS else []):
                        for field in FIELDS:
                            self.assertIsNone(row[field], field)
                    if not PROCFS:
                        for row in connected:
                            self.assertGreater(row["RTT"], 0)
                            self.assertGreaterEqual(row["RecvRTT"], 0)
                            self.assertEqual(row["Retrans"], 0)

    def test_ipv4(self):
        self.check_sockets(socket.AF_INET, "127.0.0.1")

    def test_ipv6(self):
        try:
            self.check_sockets(socket.AF_INET6, "::1")
        except OSError as error:
            if error.errno in (errno.EAFNOSUPPORT, errno.EADDRNOTAVAIL):
                self.skipTest("IPv6 loopback is unavailable")
            raise


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plugin", type=Path)
    parser.add_argument("--procfs", action="store_true", help="expect no Linux TCP_INFO measurements")
    args = parser.parse_args()
    PLUGIN = args.plugin.resolve(strict=True)
    PROCFS = args.procfs
    unittest.main(argv=[__file__])
