# SPDX-License-Identifier: GPL-3.0-or-later
"""Run with python3 stream-vnode-stop-test.py /path/to/netdata as an unprivileged user.

A loopback parent also collects the vnode, then accepts its retry. Make the
plugin exit while that handshake is pending. The Agent must close the link
without dispatching any data. Includes the real 30-60 second retry delay.
"""

import http.client
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import uuid


def configure(root, port, parent_port, guid):
    dirs = ["config", "stock config", "stock data", "home", "cache", "plugins", "lib", "log", "web", "run"]
    config = "[directories]\n"
    for name in dirs:
        path = root / name.replace(" ", "")
        path.mkdir()
        config += f"  {name} = {path}\n"
    (root / "config/netdata.conf").write_text(config + f"""
[db]
  mode = ram
  retention = 60
[web]
  bind to = 127.0.0.1:{port}
[health]
  enabled = no
[plugins]
  enable running new plugins = no
  retrytest = yes
""")
    (root / "config/stream.conf").write_text(f"""
[stream]
  enabled = yes
  destination = 127.0.0.1:{parent_port}
  api key = {uuid.uuid4()}
  reconnect delay = 5
""")
    plugin = root / "plugins/retrytest.plugin"
    plugin.write_text(f"""#!{sys.executable}
from pathlib import Path
import time
print("HOST_DEFINE {guid} retrytest")
print("HOST_DEFINE_END")
print("CHART test.value '' Value units test test.value line 1 1")
print("DIMENSION n '' absolute 1 1")
while not Path({str(root / 'stop')!r}).exists():
    print("HOST {guid}\\nBEGIN test.value\\nSET n = 1\\nEND\\nHOST localhost", flush=True)
    time.sleep(0.25)
print("DISABLE", flush=True)
""")
    plugin.chmod(0o700)


def query(port, path):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        conn.request("GET", path)
        return json.load(conn.getresponse())
    finally:
        conn.close()


def vnode_stream(port, guid):
    nodes = query(port, "/api/v2/node_instances")["nodes"]
    node = next(n for n in nodes if n["mg"] == guid)
    return node["instances"][0]["stream"]


def reply(conn, host_id, collecting):
    body = json.dumps(dict(
        version=1, status=200, host_id=host_id, nodes=1, receivers=0, nonce=1,
        first_time_s=1, last_time_s=2, db_status="online", db_liveness="stale",
        ingest_type="virtual" if collecting else "archived",
        ingest_status="online" if collecting else "archived",
    )).encode()
    conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n" % len(body) + body)


def exercise(agent, root, port, parent, guid):
    host_id = str(uuid.uuid4())
    probes = 0
    deadline = time.monotonic() + 95
    while agent.poll() is None and time.monotonic() < deadline:
        parent.settimeout(1)
        try:
            conn, _ = parent.accept()
        except socket.timeout:
            continue
        with conn:
            conn.settimeout(5)
            with conn.makefile("rb") as request:
                first = request.readline()
                while request.readline() not in (b"\r\n", b""):
                    pass

            if guid.encode() not in first:  # The Agent also streams localhost.
                reply(conn, host_id, True)
                continue

            if first.startswith(b"GET "):
                # Query the same parent while its stream_info request is outstanding.
                parents = vnode_stream(port, guid)["destination"]["parents"]
                assert parents[0]["last_handshake"] == "CONNECTING", parents
                probes += 1
                reply(conn, host_id, probes == 1)
                continue

            assert first.startswith(b"STREAM ") and probes == 2, "expected a retry after the virtual answer"
            (root / "stop").touch()
            until = time.monotonic() + 5
            while query(port, "/api/v3/stream_info?machine_guid=" + guid)["ingest_type"] != "archived":
                if time.monotonic() >= until:
                    raise AssertionError("plugin teardown did not take the vnode offline")
                time.sleep(0.1)

            conn.sendall(b"Hit me baby, push them over...")  # STREAM v1
            if conn.recv(1) or agent.poll() is not None:
                raise AssertionError("expected the running Agent to close the cancelled stream")

            stream = vnode_stream(port, guid)
            reason = stream.get("reason")
            handshake = stream["destination"]["parents"][0].get("last_handshake")
            if reason != "VNODE PLUGIN EXIT" or handshake != reason:
                raise AssertionError(f"plugin exit reported as {reason!r}, parent reason {handshake!r}")
            return
    raise AssertionError(f"no retry handshake after {probes} probes, Agent exit code {agent.poll()}")


def main(binary):
    with tempfile.TemporaryDirectory() as tmp, socket.socket() as parent:
        root = Path(tmp)
        guid = str(uuid.uuid4())
        parent.bind(("127.0.0.1", 0))
        parent.listen()
        with socket.socket() as web:
            web.bind(("127.0.0.1", 0))
            port = web.getsockname()[1]
            configure(root, port, parent.getsockname()[1], guid)

        env = dict(os.environ, NETDATA_RUN_DIR=str(root / "run"), DO_NOT_TRACK="1")
        agent = subprocess.Popen([binary, "-D", "-c", root / "config/netdata.conf"], cwd=root, env=env)
        try:
            exercise(agent, root, port, parent, guid)
        finally:
            if agent.poll() is None:
                agent.terminate()
            agent.wait(timeout=45)
    print("Vnode retry cancellation passed")


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve())
