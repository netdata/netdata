#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise real HTTP queries over collected DBengine data in an isolated internal-check Agent."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import gzip
import http.client
import json
import os
from pathlib import Path
import shlex
import subprocess
import tempfile
import time
from urllib.parse import urlencode

from qualification import request_records
from storage import REPO, make_fixture, safe_parent, sha256, source_binding

HOST_CASES = {"context-prepare", "context-step", "chart-prepare", "chart-step", "dimension-prepare",
              "dimension-step", "context-owner", "query-references", "unloaded-cancel", "loading-cancel",
              "loading-complete", "unloaded-reset"}


def configuration(root, codec):
    names = [("config", "config"), ("stock config", "stock"), ("stock data", "stock"),
             ("cache", "cache"), ("lib", "lib"), ("home", "lib"), ("log", "log"),
             ("web", "web"), ("plugins", "plugins")]
    text = "[directories]\n" + "".join(f"    {key} = {safe_parent(root / value)}\n" for key, value in names)
    text += "[global]\n    hostname = promql-fixture-main\n    libuv worker threads = 16\n"
    text += f"[db]\n    db = dbengine\n    update every = 1\n    storage tiers = 1\n    dbengine page type = {codec}\n"
    text += (
        "    dbengine page cache size = 16MiB\n    dbengine extent cache size = 16MiB\n"
        "    dbengine tier 0 retention time = 0\n"
    )
    text += "[web]\n    mode = static-threaded\n    bind to = 127.0.0.1:0\n    web server threads = 2\n"
    for feature in ["connections", "dashboard", "badges", "netdata.conf", "management"]:
        text += f"    allow {feature} from = localhost 127.0.0.1\n    allow {feature} by dns = no\n"
    text += (
        "[logs]\n    daemon = stderr\n    collector = stderr\n    access = stderr\n    health = stderr\n"
        "    debug = stderr\n"
    )
    text += "[health]\n    enabled = no\n[ml]\n    enabled = no\n[registry]\n    enabled = no\n"
    text += "[stream]\n    enabled = no\n[plugins]\n    enable running new plugins = no\n"
    for plugin in ["proc", "diskspace", "cgroups", "tc", "idlejitter", "statsd", "apps", "go.d", "charts.d",
                   "python.d", "debugfs", "perf", "slabinfo", "ioping", "ebpf", "systemd-journal", "network-viewer",
                   "timex", "profile"]:
        text += f"    {plugin} = no\n"
    (root / "config/netdata.conf").write_text(text)
    (root / "config/.opt-out-from-anonymous-statistics").write_text("")
    (root / "config/stream.conf").write_text("[stream]\n    enabled = no\n")


def request(port, target, method="GET", payload=None, compressed=False):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
    headers = {"Connection": "close", "Accept-Encoding": "gzip" if compressed else "identity"}
    if payload is not None:
        headers["Content-Type"] = "application/x-www-form-urlencoded"
    try:
        started = time.perf_counter_ns()
        connection.request(method, target, body=payload, headers=headers)
        response = connection.getresponse()
        wire = response.read()
        finished = time.perf_counter_ns()
        result = {"status": response.status, "headers": dict(response.getheaders()), "wire_bytes": len(wire),
                  "wire_started_ns": started, "wire_finished_ns": finished, "wire_elapsed_ns": finished - started}
        if response.getheader("Content-Length") is not None and int(response.getheader("Content-Length")) != len(wire):
            raise RuntimeError("HTTP Content-Length differs from delivered bytes")
        body = gzip.decompress(wire) if response.getheader("Content-Encoding") == "gzip" else wire
        result["body_bytes"] = len(body)
        return result, body
    finally:
        connection.close()


def target(endpoint, parameters, prefix=""):
    return prefix + "/api/v1/" + endpoint + "?" + urlencode(parameters, doseq=True)


def fixture_expressions():
    gauge = 'sum(fixture_http{netdata_dimension_id="gauge"})'
    counter = 'scalar(fixture_http{netdata_dimension_id="counter"})'
    average = 'sum(avg_over_time(fixture_http{netdata_dimension_id="gauge"}[3s]))'
    buckets = ('label_replace(fixture_http{netdata_dimension_id="gauge"},"le","1","netdata_dimension_id","gauge") or '
               'label_replace(fixture_http{netdata_dimension_id="gauge"},"le","+Inf","netdata_dimension_id","gauge")')
    quantile = f"sum(histogram_quantile(0.5,({buckets})))"
    grouped_buckets = " or ".join(
        f'label_replace(({buckets}),"fixture_group","{group}","netdata_dimension_id","gauge")'
        for group in ["a", "b", "c"])
    grouped_quantile = f"sum(histogram_quantile(0.5,({grouped_buckets})))"
    rate = 'scalar(rate(fixture_http{netdata_dimension_id="counter"}[3s]))'
    return {"gauge": gauge, "counter": counter, "average": average, "quantile": quantile,
            "grouped_quantile": grouped_quantile, "rate": rate}


def request_footprints(root, transactions):
    return request_records(root / "agent.stderr", transactions)


def qualify(binary, codec, run, observe=None):
    root = make_fixture(run, codec)
    configuration(root, "raw" if codec == "array" else "gorilla")
    runtime = root / "run"
    runtime.mkdir(mode=0o700)
    runtime = safe_parent(runtime)
    if runtime.parent != root or runtime.stat().st_uid != os.getuid() or runtime.stat().st_mode & 0o077:
        raise RuntimeError("fixture runtime directory is not private")
    pipe = runtime / "netdata.pipe"
    if len(os.fsencode(pipe)) >= 104:
        raise RuntimeError("fixture command-pipe path exceeds the portable local-socket length")
    environment = {key: value for key, value in os.environ.items() if not key.startswith("NETDATA_")}
    environment.update(PROMQL_PROTOTYPE_FIXTURE_ROOT=str(root), DO_NOT_TRACK="1",
                       NETDATA_RUN_DIR=str(runtime), NETDATA_PIPENAME=str(pipe))
    command = [str(binary), "-D", "-c", "config/netdata.conf", "-W", "promql-http-fixture"]
    print(f"{codec}: {shlex.join(command)}", flush=True)
    item = {"codec": codec, "command": command, "checks": [], "passed": False}
    ready = None
    identified = False
    with (root / "agent.stdout").open("wb") as stdout, (root / "agent.stderr").open("wb") as stderr:
        process = subprocess.Popen(command, cwd=root, env=environment, stdout=stdout, stderr=stderr)
        item["pid"] = process.pid
        (root / "process.json").write_text(json.dumps(item, indent=2) + "\n")
        try:
            deadline = time.monotonic() + 60
            ready_path = root / "cache/promql-live-ready.json"
            while time.monotonic() < deadline:
                if process.poll() is not None:
                    raise RuntimeError(f"fixture exited before readiness: {process.returncode}")
                if ready_path.exists():
                    try:
                        ready = json.loads(ready_path.read_text())
                    except json.JSONDecodeError:
                        pass
                    if ready is not None:
                        break
                time.sleep(0.05)
            if ready is None or ready["pid"] != process.pid:
                raise RuntimeError("the owned fixture did not publish readiness")
            port, base = ready["port"], ready["base"]
            info, body = request(port, "/api/v1/info")
            identity = json.loads(body)
            if (
                info["status"] != 200
                or identity.get("uid") != ready["host"]
                or "promql-fixture-main" not in identity.get("mirrored_hosts", [])
            ):
                raise RuntimeError("HTTP instance identity differs from the owned fixture")
            identified = True
            item["ready"] = ready
            if not pipe.is_socket():
                raise RuntimeError("owned Agent did not create its private command pipe")
            item["runtime"] = {"directory": str(runtime.relative_to(root)), "pipe": str(pipe.relative_to(root)),
                               "private_pipe_created": True}

            def check(
                name,
                endpoint,
                parameters,
                expected=None,
                method="GET",
                payload=None,
                prefix="",
                status=200,
                compressed=False,
                inspect=None,
            ):
                observed, body = request(port, target(endpoint, parameters, prefix), method, payload, compressed)
                value = json.loads(body)
                record = {"name": name, **observed, "passed": False}
                item["checks"].append(record)
                if (
                    observed["status"] != status
                    or (expected is not None and value != expected)
                    or (inspect is not None and not inspect(value))
                ):
                    capture = root / f"failed-response-{len(item['checks'])}.json.gz"
                    capture.write_bytes(gzip.compress(body, mtime=0))
                    record["failed_response"] = {"file": capture.name, "sha256": sha256(capture)}
                    raise RuntimeError(f"{name}: unexpected HTTP result: {body[:800]!r}")
                if compressed and observed["headers"].get("Content-Encoding") != "gzip":
                    raise RuntimeError(f"{name}: requested gzip response was not encoded")
                record["passed"] = True
                return value

            def scalar(value, when=base + 4):
                return {"status": "success", "data": {"resultType": "scalar", "result": [when, str(value)]}}

            local, child = "/host/" + ready["host"], "/host/" + ready["child"]
            for scope_name, scope, count in [("fleet", "", 12), ("local", local, 6), ("child", child, 6)]:
                check(f"description-samples-{scope_name}", "query",
                      {"query": "scalar(count(fixture_descriptions == 1))", "time": base + 1},
                      scalar(count, base + 1), prefix=scope)
            basic_metadata = [{"type": kind, "help": "HTTP collection fixture", "unit": "KiB"}
                              for kind in ("counter", "gauge")]
            # Chart creation normalizes quotes, slashes and trailing whitespace before contexts owns the title.
            long_title = "Z" * 9000 + " quote' slash/ line"
            for scope_name, scope in [("fleet", ""), ("local", local), ("child", child)]:
                for metric in ("fixture.http", "fixture_http"):
                    check(f"metadata-{scope_name}-{metric}", "metadata", {"metric": metric},
                          {"status": "success", "data": {metric: basic_metadata}}, prefix=scope)
                titles = ["Child description", "Local description"] if not scope else [
                    "Local description" if scope == local else "Child description"]
                descriptions = [{"type": "gauge", "help": title, "unit": "KiB"}
                                for title in ["Common description", long_title, *titles]]
                descriptions.append({"type": "gauge", "help": "Common description", "unit": "MiB"})
                for metric in ("fixture.descriptions", "fixture_descriptions"):
                    wanted = list(descriptions)
                    if metric == "fixture_descriptions":
                        wanted.append({"type": "gauge", "help": "Alias collision", "unit": "KiB"})
                    wanted.sort(key=lambda x: (x["type"], x["help"], x["unit"]))
                    for compressed in (False, True):
                        check(f"metadata-large-{scope_name}-{metric}-{compressed}", "metadata", {"metric": metric},
                              {"status": "success", "data": {metric: wanted}}, prefix=scope, compressed=compressed)
                    check(
                        f"metadata-per-limit-{scope_name}-{metric}",
                        "metadata",
                        {"metric": metric, "limit_per_metric": 2},
                        {"status": "success", "data": {metric: wanted[:2]}},
                        prefix=scope,
                    )
            for compressed in (False, True):
                check(f"metadata-zero-{compressed}", "metadata", {"limit": 0},
                      {"status": "success", "data": {}}, compressed=compressed)
            check("metadata-all-name-limit", "metadata", {"limit": 1, "limit_per_metric": 1},
                  {"status": "success", "data": {"fixture.descriptions": [
                      {"type": "gauge", "help": "Child description", "unit": "KiB"}]}})
            expressions = fixture_expressions()
            gauge, counter = expressions["gauge"], expressions["counter"]
            for name, scope, value in [("fleet-gauge", "", 12), ("local-gauge", local, 5), ("child-gauge", child, 7)]:
                check(name, "query", {"query": f"scalar({gauge})", "time": base + 4}, scalar(value), prefix=scope)

            def resource_stats(value, failed=False):
                stats = value.get("stats", {}) if failed else value.get("data", {}).get("stats", {})
                resources = stats.get("netdata", {})
                memory = resources.get("memoryBytes", {})
                selection = resources.get("selection", {})
                return (
                    resources.get("snapshot") == ("execution-report" if failed else "evaluation-before-output-commit")
                    and selection.get("contextsVisited", -1)
                    >= selection.get("contextsAdmitted", -2)
                    >= selection.get("candidateContexts", -3)
                    >= 0
                    and selection.get("instancesVisited", -1) >= selection.get("candidateInstances", -2) >= 0
                    and selection.get("metricsVisited", -1) >= selection.get("candidateMetrics", -2) >= 0
                    and len(memory) == 8
                    and all(
                        set(v) == {"current", "peak", "acquired", "released", "overflowed"}
                        and v["peak"] >= v["current"]
                        for v in memory.values()
                    )
                    and len(resources.get("storage", {}).get("tiers", [])) > 0
                )

            for mode in ["true", "all", "false"]:
                for compressed in [False, True]:
                    check(
                        f"statistics-{mode}-{compressed}",
                        "query",
                        {"query": f"scalar({gauge})", "time": base + 4, "stats": mode},
                        compressed=compressed,
                        inspect=lambda value, mode=mode: (
                            value["data"]["result"] == [base + 4, "12"]
                            and (
                                resource_stats(value)
                                if mode == "all"
                                else set(value["data"]["stats"]) == {"timings", "samples"}
                            )
                        ),
                    )

            def selection_result(value, hit):
                selection = value["data"]["stats"]["netdata"]["selection"]
                return (resource_stats(value) and bool(value["data"]["result"]) == hit and
                        all(selection[key] > 0 for key in
                            ("candidateContexts", "candidateInstances", "candidateMetrics", "aliasesEmitted")) and
                        all((selection[key] > 0) == hit for key in ("cursorsOpened", "readersOpened")))

            check("statistics-selection-hit", "query",
                  {"query": 'fixture_http{fixture_role="child"}', "time": base + 4, "stats": "all"},
                  inspect=lambda value: selection_result(value, True))
            gauge_leaf = 'fixture_http{netdata_dimension_id="gauge"}'
            counter_leaf = 'fixture_http{netdata_dimension_id="counter"}'
            for name, expr, forward, count in [
                ("direct", gauge_leaf, 1, 2), ("average", f"avg_over_time({gauge_leaf}[3s])", 1, 2),
                ("rate", f"rate({counter_leaf}[3s])", 1, 2), ("offset", gauge_leaf + " offset 1s", 0, 2),
                ("timestamp", f"{gauge_leaf} @ {base + 3}", 0, 2), ("aggregation", f"sum({gauge_leaf})", 0, 1),
            ]:
                check("range-path-" + name, "query_range",
                      {"query": expr, "start": base + 3, "end": base + 5, "step": 1, "stats": "all"},
                      inspect=lambda doc, expected=count: len(doc["data"]["result"]) == expected)
            # Shifting both the evaluation clock and the storage offset by one second preserves the input.
            for name, leaf, direct, offset in [
                ("selector", gauge_leaf, "{}", "{} offset 1s"),
                ("average", gauge_leaf, "avg_over_time({}[4s])", "avg_over_time({}[4s] offset 1s)"),
                ("rate", counter_leaf, "rate({}[4s])", "rate({}[4s] offset 1s)"),
            ]:
                packets = []
                for shift, expression in enumerate((direct, offset)):
                    reply = check(f"range-equivalent-{name}-{shift}", "query_range",
                                  {"query": expression.format(leaf), "start": base + 3 + shift,
                                   "end": base + 7 + shift, "step": 1, "stats": "all"},
                                  inspect=lambda doc, path=1 - shift: len(doc["data"]["result"]) == 2)
                    rows = [(row["metric"], [(t - shift, value) for t, value in row["values"]])
                            for row in reply["data"]["result"]]
                    packets.append((rows, reply.get("infos"), reply.get("warnings"),
                                    reply["data"]["stats"]["samples"]["totalQueryableSamples"]))
                if not packets[0][0] or packets[0] != packets[1]:
                    raise RuntimeError(f"{name}: forward rows, annotations or logical sample count differ: {packets!r}")
            check("statistics-postfilter-empty", "query",
                  {"query": 'fixture_http{fixture_role="absent"}', "time": base + 4, "stats": "all"},
                  inspect=lambda value: selection_result(value, False))
            check("statistics-empty", "query", {"query": "missing_fixture_metric", "time": base + 4, "stats": "all"},
                  inspect=lambda value: resource_stats(value) and value["data"]["result"] == [] and
                  value["data"]["stats"]["netdata"]["selection"]["contextsVisited"] > 0 and
                  all(value["data"]["stats"]["netdata"]["selection"][key] == 0 for key in
                      ("contextsAdmitted", "instancesVisited", "metricsVisited", "cursorsOpened", "readersOpened")))
            check("statistics-timeout", "query", {"query": "1", "time": base + 4, "stats": "all", "timeout": "0"},
                  status=503, inspect=lambda value: resource_stats(value, failed=True))
            check("statistics-execution-error", "query",
                  {"query": "fixture_http + on(netdata_units) fixture_http", "time": base + 4, "stats": "all"},
                  status=422, inspect=lambda value: resource_stats(value, failed=True))
            check("statistics-parse-error", "query", {"query": "(", "stats": "all"}, status=400,
                  inspect=lambda value: "stats" not in value)
            average = expressions["average"]
            for name, scope, value in [
                ("fleet-average", "", 12),
                ("local-average", local, 5),
                ("child-average", child, 7),
            ]:
                check(name, "query", {"query": f"scalar({average})", "time": base + 4}, scalar(value), prefix=scope)
            check(
                "fleet-average-range",
                "query_range",
                {"query": average, "start": base + 3, "end": base + 5, "step": 1},
                {
                    "status": "success",
                    "data": {
                        "resultType": "matrix",
                        "result": [{"metric": {}, "values": [[base + index, "12"] for index in range(3, 6)]}],
                    },
                },
            )
            counted = 'count by(netdata_host_id)(count_over_time(fixture_http{netdata_dimension_id="gauge"}[3s]))'
            current = ('count by(netdata_host_id)(fixture_http{netdata_dimension_id="gauge",'
                       f'netdata_host_id="{ready["child"]}"' + '})')
            for operation, hosts in [("and", [ready["child"]]), ("unless", [ready["host"]]),
                                     ("or", [ready["host"], ready["child"]])]:
                expected = {"status": "success", "data": {"resultType": "matrix", "result": [
                    {"metric": {"netdata_host_id": host},
                     "values": [[base + index, "1"] for index in range(3, 6)]}
                    for host in sorted(hosts)]}}

                def counted_result(value, expected=expected):
                    if value.get("status") != "success" or value.get("data", {}).get("resultType") != "matrix":
                        return False
                    value["data"]["result"].sort(key=lambda row: row["metric"]["netdata_host_id"])
                    return value == expected

                check(f"fleet-counted-{operation}", "query_range",
                      {"query": f"(({counted})) {operation} on(netdata_host_id) (({current}))",
                       "start": base + 3, "end": base + 5, "step": 1}, inspect=counted_result)
            quantile = expressions["quantile"]
            for name, scope, value in [
                ("fleet-histogram-quantile", "", 1),
                ("local-histogram-quantile", local, 0.5),
                ("child-histogram-quantile", child, 0.5),
            ]:
                check(name, "query", {"query": f"scalar({quantile})", "time": base + 4}, scalar(value), prefix=scope)
            check(
                "fleet-histogram-quantile-range",
                "query_range",
                {"query": quantile, "start": base + 3, "end": base + 5, "step": 1},
                {
                    "status": "success",
                    "data": {
                        "resultType": "matrix",
                        "result": [{"metric": {}, "values": [[base + index, "1"] for index in range(3, 6)]}],
                    },
                },
            )
            grouped_quantile = expressions["grouped_quantile"]
            for name, scope, value in [
                ("fleet-grouped-histogram", "", 3),
                ("local-grouped-histogram", local, 1.5),
                ("child-grouped-histogram", child, 1.5),
            ]:
                check(
                    name,
                    "query",
                    {"query": f"scalar({grouped_quantile})", "time": base + 4},
                    scalar(value),
                    prefix=scope,
                )
            check(
                "fleet-grouped-histogram-range",
                "query_range",
                {"query": grouped_quantile, "start": base + 3, "end": base + 5, "step": 1},
                {
                    "status": "success",
                    "data": {
                        "resultType": "matrix",
                        "result": [{"metric": {}, "values": [[base + index, "3"] for index in range(3, 6)]}],
                    },
                },
            )
            check(
                "context-name",
                "query",
                {"query": 'scalar(sum({__name__="fixture.http",netdata_dimension_id="gauge"}))', "time": base + 4},
                scalar(12),
            )
            check("collected-counter", "query", {"query": counter, "time": base + 4}, scalar(8), prefix=local)
            check("counter-reset", "query", {"query": counter, "time": base + 6}, scalar(0, base + 6), prefix=local)
            check("counter-rate", "query", {"query": expressions["rate"], "time": base + 4}, prefix=local,
                  inspect=lambda v: {k: value for k, value in v.items() if k != "infos"} == scalar(2) and
                  len(v.get("infos", [])) == 1 and "metric might not be a counter" in v["infos"][0] and
                  "fixture_http" in v["infos"][0] and v["infos"][0].endswith("(1:13)"))
            check("form-post", "query", {"query": "2", "time": base + 4}, scalar(1), method="POST", payload="query=1")
            check(
                "label-values",
                "label/netdata_units/values",
                {"match[]": "fixture_http"},
                {"status": "success", "data": ["KiB"]},
            )
            for name, scope in [("fleet-names", ""), ("local-names", local), ("child-names", child)]:
                check(name, "label/__name__/values", {"match[]": '{__name__=~"fixture[._]http"}'},
                      {"status": "success", "data": ["fixture.http", "fixture_http"]}, prefix=scope)
            check(
                "unfiltered-names",
                "label/__name__/values",
                {"start": base, "end": base + 10},
                {
                    "status": "success",
                    "data": ["fixture.descriptions", "fixture.http", "fixture_descriptions", "fixture_http"],
                },
            )
            check("filtered-names", "label/__name__/values", {"match[]": 'fixture_http{netdata_dimension_id="gauge"}'},
                  {"status": "success", "data": ["fixture_http"]})
            check(
                "dimension-values",
                "label/netdata_dimension_id/values",
                {"match[]": "fixture_http"},
                {"status": "success", "data": ["counter", "gauge"]},
            )
            check(
                "labels",
                "labels",
                {"match[]": "fixture_http"},
                inspect=lambda v: (
                    v["status"] == "success"
                    and {"__name__", "netdata_host_id", "netdata_units", "fixture_role"} <= set(v["data"])
                ),
            )
            for name, scope, count in [("fleet-series", "", 4), ("local-series", local, 2)]:
                check(name, "series", {"match[]": "fixture_http", "start": base, "end": base + 10}, prefix=scope,
                      inspect=lambda v, count=count: v["status"] == "success" and len(v["data"]) == count)
            for compressed in [False, True]:
                check(
                    "range-gzip" if compressed else "range-plain",
                    "query_range",
                    {"query": "vector(1)", "start": base, "end": base + 99999, "step": 1},
                    compressed=compressed,
                    inspect=lambda v: (
                        v["status"] == "success"
                        and v["data"]["resultType"] == "matrix"
                        and len(v["data"]["result"]) == 1
                        and v["data"]["result"][0]["metric"] == {}
                        and len(v["data"]["result"][0]["values"]) == 100000
                        and all(
                            point == [base + index, "1"] for index, point in enumerate(v["data"]["result"][0]["values"])
                        )
                    ),
                )
            check("expired-timeout", "query", {"query": "1", "time": base, "timeout": "0"}, status=503,
                  inspect=lambda v: v["status"] == "error" and v["errorType"] == "timeout")
            check("parse-error", "query", {"query": "sum(", "time": base}, status=400,
                  inspect=lambda v: v["status"] == "error" and v["errorType"] == "bad_data")
            if os.environ.get("PROMQL_QUALIFICATION_PLAN") == "1":
                # Native selection and engine retirement can write records on different threads.
                def trace_request(i):
                    params = {"query": f"scalar({gauge})", "time": base + 4}
                    if i % 4 == 0:
                        check(f"trace-overlap-{i}", "query", {**params, "timeout": "0"}, status=503,
                              inspect=lambda v: v["errorType"] == "timeout")
                    else:
                        check(f"trace-overlap-{i}", "query", params, scalar(12))

                with ThreadPoolExecutor(max_workers=4) as pool:
                    list(pool.map(trace_request, range(32)))
            if observe is not None:
                item["measurements"] = observe(root, ready)
            item["passed"] = True
        finally:
            if process.poll() is None and identified and ready is not None and ready.get("pid") == process.pid:
                try:
                    item["shutdown"], _ = request(ready["port"], "/exit")
                except (OSError, http.client.HTTPException) as error:
                    item["shutdown_read_error"] = str(error)
            try:
                item["exit"] = process.wait(timeout=60)
                if item["exit"] != 0:
                    item["passed"] = False
                    raise RuntimeError(f"owned Agent exited with status {item['exit']}")
            finally:
                stdout.flush()
                rows = [
                    json.loads(line)
                    for line in (root / "agent.stdout").read_text().splitlines()
                    if line.startswith("{")
                ]
                item["host_readiness"] = rows
                if {row.get("host_readiness_case") for row in rows} != HOST_CASES or any(
                    row.get("errors") for row in rows
                ):
                    item["passed"] = False
                (root / "result.json").write_text(json.dumps(item, indent=2) + "\n")
    if not item["passed"]:
        raise RuntimeError("initial host metadata qualification failed")
    if os.environ.get("PROMQL_QUALIFICATION_FOOTPRINT") == "1" or os.environ.get("PROMQL_QUALIFICATION_PLAN") == "1":
        ids = [check["headers"].get("X-Transaction-ID") for check in item["checks"]]
        receipts = request_footprints(root, ids)
        for check, transaction in zip(item["checks"], ids):
            check["footprint"] = receipts[transaction]
        by_name = {check["name"]: check["footprint"] for check in item["checks"]}
        hit = by_name["statistics-selection-hit"]
        if (hit["matchedSeries"] == 0 or hit["combinedPeak"] <= hit["ownedPeak"] or
                by_name["statistics-postfilter-empty"]["matchedSeries"] or
                by_name["statistics-selection-hit"]["maximumDistinctPages"] == 0 or
                by_name["statistics-empty"]["maximumDistinctPages"] != 0):
            raise RuntimeError("selected or pruned query did not account for the expected cache references")
        if os.environ.get("PROMQL_QUALIFICATION_PLAN") == "1":
            counter_id = next(c["headers"]["X-Transaction-ID"] for c in item["checks"] if c["name"] == "counter-rate")
            census = root / "selected-census.txt"
            counter = request_records(root / "agent.stderr", [counter_id], census=census, tiers=[0, 1])[counter_id]
            if (counter["physicalSeries"] != 1 or counter["selectorSitesWithMatches"] != 1 or
                    counter["counterBasisSha256"] == by_name["statistics-empty"]["counterBasisSha256"] or
                    {line.split()[1] for line in census.read_text().splitlines()} != {"0", "1"}):
                raise RuntimeError("counter plan, physical IDs or reconstruction basis missing")
        (root / "result.json").write_text(json.dumps(item, indent=2) + "\n")
    return item


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--codecs", nargs="+", choices=["array", "gorilla"], default=["array", "gorilla"])
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    parent = safe_parent(REPO / ".tmp")
    run = Path(tempfile.mkdtemp(prefix="live-api-", dir=parent)).resolve(strict=True)
    if run.parent != parent or run.stat().st_mode & 0o077:
        raise RuntimeError("invalid private fixture directory")
    receipt = {"binary_sha256": sha256(binary), "sources": source_binding(), "runs": [], "passed": False}
    receipt["sources"][str(Path(__file__).resolve().relative_to(REPO))] = sha256(Path(__file__).resolve())
    try:
        for codec in args.codecs:
            receipt["runs"].append(qualify(binary, codec, run))
        current = source_binding()
        current[str(Path(__file__).resolve().relative_to(REPO))] = sha256(Path(__file__).resolve())
        if current != receipt["sources"] or sha256(binary) != receipt["binary_sha256"]:
            raise RuntimeError("source or binary changed during qualification")
        receipt["passed"] = True
    finally:
        (run / "receipt.json").write_text(json.dumps(receipt, indent=2) + "\n")
        print(f"receipt: {run / 'receipt.json'}", flush=True)


if __name__ == "__main__":
    main()
