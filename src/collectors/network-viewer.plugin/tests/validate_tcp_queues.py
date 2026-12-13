#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise the Linux network-connections Function on live loopback sockets."""

import argparse
import errno
import json
import os
from pathlib import Path
import select
import socket
import subprocess  # nosec B404
import tempfile
import unittest


LISTENER = ("AcceptQueue", "ListenBacklog")
STREAM = ("SendQueue", "ReceiveQueue")


class TCPQueues(unittest.TestCase):
    def table(self, mode):
        with tempfile.TemporaryDirectory() as run_dir:
            # Only execute the explicitly selected build. No shell or user-supplied command.
            result = subprocess.run(  # nosec B603
                [PLUGIN, "--test", f"network-connections sockets:{mode}"],
                input="{}", text=True, capture_output=True, check=True, timeout=30,
                env=dict(os.environ, NETDATA_RUN_DIR=run_dir),
            )
        table = json.loads(result.stdout)
        self.assertEqual(table["status"], 200)
        columns = table["columns"]
        keys = sorted(columns, key=lambda key: columns[key]["index"])
        self.assertEqual([columns[key]["index"] for key in keys], list(range(len(keys))))
        for row in table["data"]:
            self.assertEqual(len(row), len(keys))
        return columns, [dict(zip(keys, row)) for row in table["data"]]

    def check_column(self, columns, rows, key, units):
        self.assertIn(key, list(columns))
        col = columns[key]
        self.assertEqual(col["type"], "integer")
        self.assertTrue(col["visible"] and col["sortable"])
        self.assertEqual(col["units"], units)
        self.assertEqual(col["filter"], "range")
        values = [row[key] for row in rows if row[key] is not None]
        self.assertEqual(col.get("max"), max(values, default=None))

    def test_grouped_view(self):
        columns, _ = self.table("aggregated")
        self.assertTrue(set(LISTENER + STREAM).isdisjoint(columns))

    def test_idle_ipv6_listener(self):
        try:
            listener = socket.socket(socket.AF_INET6)
        except OSError as error:
            if error.errno == errno.EAFNOSUPPORT:
                self.skipTest("IPv6 is disabled")
            raise
        with listener:
            try:
                listener.bind(("::1", 0))
            except OSError as error:
                if error.errno == errno.EADDRNOTAVAIL:
                    self.skipTest("IPv6 loopback is unavailable")
                raise
            listener.listen(7)
            columns, rows = self.table("detailed")
            for key in LISTENER:
                self.check_column(columns, rows, key, "connections")
            idle, = [row for row in rows if row["Protocol"] == "tcp6"
                     and row["LocalIP"] == "::1" and row["LocalPort"] == listener.getsockname()[1]]
            self.assertEqual(idle["AcceptQueue"], 0)
            self.assertEqual(idle["ListenBacklog"], None if PROCFS else 7)

    def test_listener(self):
        with socket.socket() as listener, socket.socket() as client, socket.socket(type=socket.SOCK_DGRAM) as udp:
            listener.bind(("127.0.0.1", 0))
            listener.listen(0)
            udp.bind(("127.0.0.1", 0))
            client.settimeout(3)
            client.connect(listener.getsockname())
            self.assertTrue(select.select([listener], [], [], 3)[0], "connection was not queued")
            columns, rows = self.table("detailed")
            for key in LISTENER:
                self.check_column(columns, rows, key, "connections")

            def local(sock, protocol):
                ip, port = sock.getsockname()
                matches = [row for row in rows if (row["LocalIP"], row["LocalPort"], row["Protocol"]) == (ip, port, protocol)]
                self.assertEqual(len(matches), 1)
                return matches[0]

            waiting = local(listener, "tcp4")
            self.assertEqual(waiting["State"], "listen")
            self.assertEqual(waiting["AcceptQueue"], 1)
            self.assertEqual(waiting["ListenBacklog"], None if PROCFS else 0)
            datagram = local(udp, "udp4")
            for row in (waiting, datagram):
                for key in STREAM:
                    self.assertIsNone(row[key])
            for row in (local(client, "tcp4"), datagram):
                for key in LISTENER:
                    self.assertIsNone(row[key])

    def test_established(self):
        with socket.socket() as listener, socket.socket() as client:
            # Leave the receiver's small window full so both queues have data during the scan.
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
            listener.bind(("127.0.0.1", 0))
            listener.listen(1)
            client.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 128 * 1024)
            client.settimeout(3)
            client.connect(listener.getsockname())
            server, _ = listener.accept()
            with server:
                server.settimeout(3)
                client.sendall(b"x" * 65536)
                self.assertEqual(server.recv(1, socket.MSG_PEEK), b"x")
                columns, rows = self.table("detailed")
                for key in STREAM:
                    self.check_column(columns, rows, key, "bytes")

                def endpoint(sock):
                    local, remote = sock.getsockname(), sock.getpeername()
                    row, = [r for r in rows if r["Protocol"] == "tcp4"
                            and (r["LocalIP"], r["LocalPort"]) == local
                            and (r["RemoteIP"], r["RemotePort"]) == remote]
                    self.assertEqual(row["State"], "established")
                    for key in LISTENER:
                        self.assertIsNone(row[key])
                    return row

                sender, receiver = endpoint(client), endpoint(server)
                self.assertGreater(sender["SendQueue"], 0)
                self.assertEqual(sender["ReceiveQueue"], 0)
                self.assertEqual(receiver["SendQueue"], 0)
                self.assertGreater(receiver["ReceiveQueue"], 0)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plugin", type=Path)
    parser.add_argument("--procfs", action="store_true", help="expect the Linux procfs fallback")
    args = parser.parse_args()
    PLUGIN = args.plugin.resolve(strict=True)
    PROCFS = args.procfs
    unittest.main(argv=[__file__])
