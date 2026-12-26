# SPDX-License-Identifier: GPL-3.0-or-later
"""Generate the grouped-count disappearance workload without retaining raw inputs."""

import struct

STALE = "7ff0000000000002"
OPERATIONS = ("left", "right", "unless", "and", "or")
LEFT = "count by(netdata_host_id,netdata_host_name,app_group)(count_over_time(app_processes[1h]))"
RIGHT = "count by(netdata_host_id,netdata_host_name,app_group)(app_processes)"


def bits(value):
    return struct.pack(">d", value).hex()


def labels(values):
    return [{"name": key.encode().hex(), "value": value.encode().hex()}
            for key, value in sorted(values.items())]


def dataset(groups):
    rows = []
    for group in range(groups):
        for instance in range(2):
            points = []
            for timestamp in range(4501):
                # Gone, stale then resumed, always present, and never collected.
                shape = group % 4
                if (shape == 3 or (shape == 0 and timestamp > 3000)
                        or (shape == 1 and 3600 < timestamp < 4200)):
                    continue
                value = STALE if shape == 1 and timestamp == 3600 else bits(float(instance + 1))
                if shape == 2 and timestamp % 97 == 0:
                    value = "7ff8000000000001"
                points.append({"time_ms": timestamp * 1000, "kind": "float", "float": value})
            rows.append({"labels": labels({
                "__name__": "app_processes", "netdata_host_id": str(group // 4),
                "netdata_host_name": "host" + str(group // 4), "app_group": "app" + str(group % 4),
                "instance": str(instance),
            }), "points": points})
    return {"schema_version": 1, "series": rows}


def expression(operation):
    if operation == "left":
        return LEFT
    if operation == "right":
        return RIGHT
    if operation not in OPERATIONS:
        raise ValueError(operation)
    return LEFT + " " + operation + " on(netdata_host_id,app_group) " + RIGHT


def requests(groups, page):
    identity = f"count-set-{groups}-{page}"
    yield {"op": "dataset", "dataset_id": identity, "dataset": dataset(groups), "page_size": page}
    for operation in OPERATIONS:
        yield {"id": operation, "dataset_id": identity, "expression": expression(operation).encode().hex(),
               "profile": "server-default", "mode": "range", "start_ms": 3600000,
               "end_ms": 4500000, "step_ms": 30000}
