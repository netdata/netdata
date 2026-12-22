# SPDX-License-Identifier: GPL-3.0-or-later
"""Run as root on a disposable Linux host with util-linux and cgroup v2:
python3 test_service_io_pressure.py /path/to/netdata

Only the Agent sees the fixture mount. No real cgroups are changed.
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
from urllib.parse import urlencode


CHART = "systemd_probe.io_some_pressure_stall_time"
ROW = "some avg10=0.00 avg60=0.00 avg300=0.00 total="
FULL = ROW.replace("some", "full") + "123000\n"


def query(root, endpoint, **params):
    conn = http.client.HTTPConnection("localhost", timeout=3)
    try:
        conn.sock = socket.socket(socket.AF_UNIX)
        conn.sock.settimeout(3)
        conn.sock.connect(str(root / "api.sock"))
        conn.request("GET", f"/api/v1/{endpoint}?{urlencode(params)}")
        response = conn.getresponse()
        assert response.status == 200, (endpoint, response.status)
        return json.load(response)
    finally:
        conn.close()


def check(root, agent):
    def charts():
        return query(root, "charts")["charts"]

    def wait_for(predicate):
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            assert agent.poll() is None, "Agent exited"
            if (root / "api.sock").exists() and predicate(charts()):
                return
            time.sleep(0.2)
        raise AssertionError(f"Timed out with charts {list(charts())}")

    def history():
        result = query(root, "data", chart=CHART, after=start, before=int(time.time()), points=120,
                       group="average", format="json", options="seconds,unaligned,flip,natural-points")
        return result["data"]

    def check_total(expected):
        values = [v for _, v in history() if v is not None]
        assert values and abs(sum(values) - expected) < 0.1, (expected, values)

    start = int(time.time()) - 1
    wait_for(lambda c: CHART in c and c[CHART]["first_entry"] > 0 and
             c[CHART]["last_entry"] >= c[CHART]["first_entry"] + 3)
    catalog = charts()
    assert [k for k in catalog if k.startswith("systemd_") and "pressure" in k] == [CHART]
    for name in ("missing", "full", "truncated", "invalid", "overflow"):
        assert f"systemd_{name}.pids_current" in catalog, name
    assert "systemd_excluded.pids_current" not in catalog
    scope = catalog["cgroup_control-scope.io_some_pressure_stall_time"]
    assert (scope["context"], scope["units"]) == ("cgroup.io_some_pressure_stall_time", "ms")
    chart = catalog[CHART]
    assert chart["context"] == "systemd.service.io_some_pressure_stall_time"
    assert (chart["units"], chart["family"], chart["chart_type"]) == ("milliseconds/s", "disk", "line")
    assert chart["chart_labels"]["service_name"] == "probe"
    assert list(chart["dimensions"]) == ["time"]
    check_total(0)  # The first 5000 ms belong to the baseline.

    pressure = root / "groups/system.slice/probe.service/io.pressure"

    def write(total):
        # Keep the inode stable for updates within a lifetime. Overwrite the whole row in one write.
        with pressure.open("r+b" if pressure.exists() else "wb") as file:
            file.write(f"{ROW}{total}\n{FULL}".encode().ljust(128, b"\n"))

    write(5500000)
    time.sleep(4)
    check_total(500)

    # Neither a partial row nor a failed open may report a zero or carry the old rate forward.
    write("")
    time.sleep(2)
    last = charts()[CHART]["last_entry"]
    pressure.rename(root / "unavailable")
    time.sleep(3)
    assert charts()[CHART]["last_entry"] == last
    # Resume near the 32-bit millisecond boundary to exercise reset vs. wrap.
    write(4_294_967_044_000)
    wait_for(lambda c: c[CHART]["last_entry"] > last + 6)
    check_total(500)
    gap = [v for t, v in history() if last < t < last + 5]
    assert gap == [None] * 4, gap
    write(4_294_967_294_000)
    time.sleep(4)
    check_total(750)

    # A decrease between scans starts another baseline.
    reset = charts()[CHART]["last_entry"]
    write(100000)
    wait_for(lambda c: c[CHART]["last_entry"] > reset + 3)
    check_total(750)

    # Reusing a chart after discovery observed removal must not connect two lifetimes.
    group = pressure.parent
    group.rename(root / "retired")
    wait_for(lambda c: CHART not in c)
    replacement = root / "replacement"
    replacement.mkdir()
    (replacement / "io.pressure").write_text(ROW + "8000000\n" + FULL)
    replacement.rename(group)
    recreated = int(time.time())
    wait_for(lambda c: CHART in c and c[CHART]["last_entry"] > recreated + 3)
    check_total(750)
    write(8100000)
    time.sleep(4)
    check_total(850)

    # A replacement can outpace the old counter without discovery ever seeing a missing path.
    new_pressure = root / "next"
    new_pressure.write_text(ROW + "9000000\n" + FULL)
    new_pressure.replace(pressure)
    time.sleep(4)
    check_total(850)
    write(9200000)
    time.sleep(4)
    check_total(1050)


def main(binary):
    with tempfile.TemporaryDirectory(prefix="service-psi-") as tmp:
        root = Path(tmp)
        for name, value in {
            "probe": ROW + "5000000\n" + FULL,
            "missing": None,
            "full": FULL,
            "truncated": ROW + "\n" + FULL,
            "invalid": ROW + "12x\n",
            "overflow": ROW + "18446744073709551616\n",
            "excluded": ROW + "1000\n",
        }.items():
            group = root / "groups/system.slice" / f"{name}.service"
            group.mkdir(parents=True)
            (group / "pids.current").write_text("1\n")
            if value is not None:
                (group / "io.pressure").write_text(value)
        scope = root / "groups/control.scope"
        scope.mkdir()
        (scope / "io.pressure").write_text(ROW + "0\n" + FULL)

        config = root / "netdata.conf"
        directories = ["config", "stock config", "stock data", "web", "plugins", "lib", "lock", "cache", "home", "log"]
        paths = []
        for directory in directories:
            path = root / directory.replace(" ", "-")
            path.mkdir()
            paths.append(f"    {directory} = {path}")
        config.write_text("""[global]
    run as user = root
    crash reports = off
[directories]
""" + "\n".join(paths) + f"""
[db]
    mode = ram
[web]
    bind to = unix:{root}/api.sock
[health]
    enabled = no
[ml]
    enabled = no
[cloud]
    enabled = no
[plugins]
    enable running new plugins = no
    cgroups = yes
    proc = no
    diskspace = no
    netdata monitoring = no
[plugin:cgroups]
    use unified cgroups = yes
    check for new cgroups every = 1s
    cgroups to match as systemd services = !/system.slice/excluded.service /system.slice/*.service
[logs]
    daemon = stderr
    collector = stderr
    access = none
""")
        cmd = ["unshare", "--mount", "--propagation", "private", "sh", "-ec",
               'mount --bind "$1" /sys/fs/cgroup; shift; exec "$@"', "fixture", root / "groups",
               binary, "-D", "-c", config, "-P", root / "agent.pid"]
        env = dict(os.environ, NETDATA_RUN_DIR=str(root), DISABLE_TELEMETRY="1", DO_NOT_TRACK="1")
        with subprocess.Popen(cmd, cwd=root, env=env) as agent:
            try:
                check(root, agent)
            finally:
                agent.terminate()
                agent.wait(timeout=20)


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve())
