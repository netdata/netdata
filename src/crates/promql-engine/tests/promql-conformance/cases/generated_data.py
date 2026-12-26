# SPDX-License-Identifier: GPL-3.0-or-later
"""The twelve small datasets of the generated queries, and what the generator knows about each of their metrics.

Each dataset has 5 to 12 series and about 40 s of samples, one per second where nothing else is said, and is made
around one kind of trouble: resets and gaps, stale markers, special floats, histograms, labels that come and go.
"""
import base64
from dataclasses import dataclass
import math
import struct

STALE = "7ff0000000000002"
# 2024-02-29 12:00:00 UTC: one dataset has times as they are in production.
NOW = 1709208000000


@dataclass(frozen=True)
class Metric:
    name: str
    kind: str           # float, counter, hist, mixed (floats and histograms) or classic (buckets)
    labels: tuple       # label names without __name__
    typical: tuple      # numbers near its samples, for thresholds


@dataclass(frozen=True)
class Series:
    name: str
    labels: dict        # without __name__
    points: list        # points of the case format


@dataclass(frozen=True)
class Dataset:
    name: str
    metrics: tuple
    series: tuple
    base: int           # time of the first sample, in milliseconds
    wire: dict          # the dataset in the case format


def bits(value):
    return STALE if value is None else struct.pack(">d", value).hex()


def number(time, value, start=None):
    """A float point; None is the stale marker."""
    point = {"time_ms": time, "kind": "float", "float": bits(value)}
    return point if start is None else point | {"start_time_ms": start}


def spans(buckets):
    out, last = [], None
    for index in sorted(buckets):
        if last is not None and index == last + 1:
            out[-1]["Length"] += 1
        else:
            out.append({"Offset": index if last is None else index - last - 1, "Length": 1})
        last = index
    return out


def histogram(time, positive, negative=None, zero=0, schema=0, integer=True, hint=0, bounds=None):
    """A native histogram point from its buckets ({index: count}); `bounds` makes one with custom buckets."""
    negative = negative or {}
    count = zero + sum(positive.values()) + sum(negative.values())
    total = 1.5 * sum(k * v for k, v in positive.items()) - 1.5 * sum(k * v for k, v in negative.items()) + count

    def encoded(side):
        values = [side[index] for index in sorted(side)]
        if integer:     # an integer histogram stores the difference from the bucket before
            return [value - before for value, before in zip(values, [0, *values])]
        return [bits(float(value)) for value in values]

    kind = "histogram" if integer else "float_histogram"
    return {"time_ms": time, "kind": kind, kind: {
        "reset_hint": hint, "schema": schema if bounds is None else -53,
        "zero_threshold": bits(0.001 if bounds is None else 0.0),
        "zero_count": zero if integer else bits(float(zero)), "count": count if integer else bits(float(count)),
        "sum": bits(float(total)), "positive_spans": spans(positive), "negative_spans": spans(negative),
        "positive_buckets": encoded(positive), "negative_buckets": encoded(negative),
        "custom_values": None if bounds is None else [bits(float(bound)) for bound in bounds]}}


def wire(series):
    """The dataset in the case format (README.md, "Case format")."""
    def encode(text):
        return base64.b64encode(text.encode()).decode()

    return {"schema_version": 1, "series": [
        {"labels": [{"name": encode(name), "value": encode(value)}
                    for name, value in sorted(({"__name__": one.name} | one.labels).items())],
         "points": sorted(one.points, key=lambda point: point["time_ms"])} for one in series]}


def seconds(first, last, step=1000):
    return range(first, last + 1, step)


def inside(time, spans):
    return any(first <= time <= last for first, last in spans)


def counters():
    def climb(rate, resets=(), skip=(), first=0, last=40000, start=False):
        out, value, begun = [], 0.0, first - 1000
        for n, t in enumerate(seconds(first, last)):
            if t in resets:
                value, begun = 0.0, t - 500
            value += rate * (1 + (n * 7 % 3))
            if not inside(t, skip):
                out.append(number(t, value, begun if start else None))
        return out

    return [
        Metric("http_total", "counter", ("job", "instance", "code"), (5, 20, 50)),
        Metric("started_total", "counter", ("job", "instance"), (10, 40)),
        Metric("job_limit", "float", ("job",), (40, 80)),
    ], [
        Series("http_total", {"job": "api", "instance": "a", "code": "200"}, climb(1, resets=(17000,))),
        Series("http_total", {"job": "api", "instance": "b", "code": "200"}, climb(2.5, skip=((9000, 16000),))),
        Series("http_total", {"job": "api", "instance": "b", "code": "500"}, climb(0.25, resets=(8000, 9000, 23000))),
        # These two alternate: never both present at one second.
        Series("http_total", {"job": "web", "instance": "a", "code": "200"},
               climb(3, skip=((5000, 9000), (15000, 19000), (25000, 29000)))),
        Series("http_total", {"job": "web", "instance": "a", "code": "500"},
               climb(4, skip=((0, 4000), (10000, 14000), (20000, 24000), (30000, 40000)))),
        Series("started_total", {"job": "api", "instance": "a"}, climb(5, resets=(12000, 30000), start=True)),
        Series("started_total", {"job": "web", "instance": "a"}, climb(1, first=6000, last=26000, start=True)),
        Series("job_limit", {"job": "api"}, [number(t, 40.0) for t in seconds(0, 40000, 2000)]),
        Series("job_limit", {"job": "web"}, [number(t, 100.0 - t / 1000) for t in seconds(4000, 40000, 3000)]),
    ]


def gauges():
    def wave(level, first, last, skip=(), stale=()):
        return [number(t, None if t in stale else level + (t // 1000 * 5 % 7) - 3)
                for t in seconds(first, last) if not inside(t, skip)]

    return [
        Metric("temp", "float", ("room", "floor"), (-3, 0, 18, 20)),
        Metric("temp_max", "float", ("room", "floor"), (6, 25)),
        Metric("floor_size", "float", ("floor",), (2, 3)),
    ], [
        Series("temp", {"room": "x", "floor": "1"}, wave(20, 0, 40000, stale=(12000, 13000))),
        Series("temp", {"room": "y", "floor": "1"}, wave(18, 0, 15000, stale=(15000,))),
        Series("temp", {"room": "z", "floor": "2"}, wave(0, 5000, 40000, skip=((20000, 26000),))),
        Series("temp", {"room": "w", "floor": "2"}, wave(-4, 22000, 40000, stale=(30000,))),
        # These collide with temp when the names go: together for room x, one after the other for room y.
        Series("temp_max", {"room": "x", "floor": "1"}, wave(25, 0, 40000)),
        Series("temp_max", {"room": "y", "floor": "1"}, wave(24, 16000, 40000)),
        Series("temp_max", {"room": "z", "floor": "2"}, wave(6, 20000, 26000)),
        Series("floor_size", {"floor": "1"}, [number(t, 2.0) for t in seconds(0, 40000, 5000)]),
        Series("floor_size", {"floor": "2"}, [number(t, 3.0) for t in seconds(0, 40000, 5000)]),
    ]


def uneven():
    odd = [100, 1300, 1301, 2999, 3000, 3001, 5500, 8750, 8999, 14000, 14010, 20000, 27777, 31000, 39999]
    return [
        Metric("flow", "float", ("rate", "id"), (-1.5, 0, 1, 7)),
        Metric("pulse", "float", ("id",), (0, 0.5, 1)),
    ], [
        Series("flow", {"rate": "dense", "id": "1"},
               [number(t, (t // 250 * 7 % 41 - 20) / 3) for t in seconds(0, 40000, 250)]),
        Series("flow", {"rate": "sparse", "id": "1"}, [number(t, t / 1000) for t in seconds(0, 40000, 7000)]),
        Series("flow", {"rate": "odd", "id": "2"}, [number(t, (n * 13 % 5) - 1.5) for n, t in enumerate(odd)]),
        Series("flow", {"rate": "single", "id": "2"}, [number(10000, 7.0)]),
        Series("flow", {"rate": "late", "id": "3"}, [number(t, 1.0) for t in seconds(33000, 40000)]),
        Series("pulse", {"id": "1"}, [number(t, float(t // 500 % 2)) for t in seconds(0, 40000, 500)]),
        Series("pulse", {"id": "2"}, [number(t, 0.5) for t in seconds(3000, 40000, 4000)]),
    ]


def special():
    nan, inf = math.nan, math.inf
    edge = {
        "nan": [nan], "some_nan": [1.0, nan, 2.0, nan, 3.0], "inf": [inf, inf, 1.0, -inf, inf], "neg_inf": [-inf],
        "zero": [0.0, -0.0, -0.0], "tiny": [5e-324, 1e-310, -5e-324], "huge": [1.7e308, -1.7e308, 1.6e308],
        "large_int": [9007199254740993.0, 9007199254740992.0, 1e18]}
    plain = {"zero": ("a", 0.0), "tiny": ("b", 1.0), "huge": ("a", -1.0)}
    return [
        Metric("edge", "float", ("kind", "group"), (0, 1, 2)),
        Metric("plain", "float", ("kind", "group"), (0, 1)),
    ], [
        *(Series("edge", {"kind": kind, "group": "ab"[n % 2]},
                 [number(t, cycle[t // 1000 % len(cycle)]) for t in seconds(0, 40000)])
          for n, (kind, cycle) in enumerate(edge.items())),
        *(Series("plain", {"kind": kind, "group": group}, [number(t, value) for t in seconds(0, 40000)])
          for kind, (group, value) in plain.items()),
    ]


def hist_int():
    def grow(schema, step, resets=(), skip=(), first=0, last=40000, stride=1000, wide=False):
        out, n = [], 0
        for t in seconds(first, last, stride):
            n = 1 if t in resets else n + 1
            positive = {0: step * n, 1: 2 * n, 3: n + 1} | ({5: n - 6, 8: 1} if wide and n > 6 else {})
            if not inside(t, skip):
                out.append(histogram(t, positive, {0: n} if step == 2 else None, zero=n // 2, schema=schema))
        return out

    return [
        Metric("rpc", "hist", ("job", "instance"), (10, 50)),
        Metric("rpc_old", "hist", ("job", "instance"), (10,)),
        Metric("rpc_weight", "float", ("job",), (0.5, 2)),
    ], [
        Series("rpc", {"job": "api", "instance": "a"}, grow(0, 3, resets=(18000,))),
        Series("rpc", {"job": "api", "instance": "b"}, grow(1, 2, skip=((10000, 17000),))),
        Series("rpc", {"job": "web", "instance": "a"}, grow(0, 1, resets=(9000, 10000), wide=True)),
        Series("rpc", {"job": "web", "instance": "c"}, grow(2, 1, first=20000, stride=2000)),
        Series("rpc_old", {"job": "api", "instance": "a"}, grow(0, 1, last=15000)),
        Series("rpc_weight", {"job": "api"}, [number(t, 2.0) for t in seconds(0, 40000)]),
        Series("rpc_weight", {"job": "web"}, [number(t, 0.5) for t in seconds(0, 30000)]),
    ]


def hist_float():
    def gauge(level, schema=0, negative=False, hint=3, first=0, last=40000, stale=(), finer=None):
        out = []
        for t in seconds(first, last):
            n = level + (t // 1000 * 3 % 5)
            out.append(number(t, None) if t in stale else histogram(
                t, {-1: n * 0.5, 0: n, 2: 1.25}, {0: 0.75, 1: n * 0.25} if negative else None, zero=n * 0.1,
                schema=1 if finer is not None and t >= finer else schema, integer=False, hint=hint))
        return out

    return [
        Metric("load", "hist", ("host", "dc"), (3, 9)),
        Metric("empty_load", "hist", ("host", "dc"), (0,)),
        Metric("dc_power", "float", ("dc",), (-1, 3)),
    ], [
        Series("load", {"host": "a", "dc": "1"}, gauge(4)),
        Series("load", {"host": "b", "dc": "1"}, gauge(2, negative=True, stale=(14000,))),
        Series("load", {"host": "c", "dc": "2"}, gauge(7, schema=2, finer=20000)),
        Series("load", {"host": "d", "dc": "2"}, gauge(1, hint=0, first=10000, last=30000)),
        Series("empty_load", {"host": "a", "dc": "1"},
               [histogram(t, {}, integer=False, hint=3) for t in seconds(0, 40000, 2000)]),
        Series("dc_power", {"dc": "1"}, [number(t, 3.0) for t in seconds(0, 40000)]),
        Series("dc_power", {"dc": "2"}, [number(t, -1.0) for t in seconds(0, 40000)]),
    ]


def hist_custom():
    def grow(bounds, integer=True, resets=(), later=None, stride=1000):
        out, n = [], 0
        for t in seconds(0, 40000, stride):
            n = 1 if t in resets else n + 1
            now = later if later is not None and t >= 21000 else bounds
            buckets = range(0, len(now) + 1, 1 if n % 2 else 2)
            out.append(histogram(t, {k: (k + 1) * n for k in buckets}, integer=integer, bounds=now))
        return out

    return [
        Metric("size", "hist", ("svc", "zone"), (5, 40)),
        Metric("size_exp", "hist", ("svc", "zone"), (5,)),
        Metric("zone_cost", "float", ("zone",), (0, 1.5)),
    ], [
        Series("size", {"svc": "a", "zone": "1"}, grow([1, 2, 5], resets=(12000,))),
        Series("size", {"svc": "b", "zone": "1"}, grow([1, 2, 5], integer=False)),
        Series("size", {"svc": "c", "zone": "2"}, grow([0.5, 2, 5, 10])),
        Series("size", {"svc": "d", "zone": "2"}, grow([1, 2, 5], later=[1, 5, 20], stride=1500)),
        Series("size_exp", {"svc": "a", "zone": "1"},
               [histogram(t, {0: t // 1000 + 1, 1: 2}) for t in seconds(0, 40000)]),
        Series("zone_cost", {"zone": "1"}, [number(t, 1.5) for t in seconds(0, 40000)]),
        Series("zone_cost", {"zone": "2"}, [number(t, 0.0) for t in seconds(0, 40000)]),
    ]


def classic():
    out = []

    def family(job, shape, rate, resets=(), first=0, last=40000, unsent=()):
        rows, n = [], 0
        for t in seconds(first, last):
            n = 1 if t in resets else n + 1
            rows.append((t, n * rate))
        for le, weight in shape.items():
            if le not in unsent:
                out.append(Series("req_bucket", {"job": job, "le": le},
                                  [number(t, float(weight * n)) for t, n in rows]))
        out.append(Series("req_sum", {"job": job}, [number(t, 0.3 * n) for t, n in rows]))
        out.append(Series("req_count", {"job": job}, [number(t, float(max(shape.values()) * n)) for t, n in rows]))

    family("api", {"0.1": 1, "0.5": 3, "1": 4, "+Inf": 5}, 2, resets=(15000,))
    family("web", {"0.1": 2, "0.5": 1, "+Inf": 3}, 1, first=6000)       # not monotonic
    family("db", {"0.1": 1, "0.5": 2, "+Inf": 2}, 1, last=25000, unsent=("+Inf",))
    return [
        Metric("req_bucket", "classic", ("job", "le"), (10, 40)),
        Metric("req_sum", "counter", ("job",), (3,)),
        Metric("req_count", "counter", ("job",), (20, 60)),
    ], out


def mixed():
    def blend(is_histogram, first=0, last=40000, level=1, stale=()):
        out = []
        for t in seconds(first, last):
            n = t // 1000 + level
            out.append(number(t, None) if t in stale else
                       histogram(t, {0: n, 1: 2 * n}, zero=1) if is_histogram(t // 1000) else number(t, float(n)))
        return out

    return [
        Metric("blend", "mixed", ("job", "z"), (10, 25)),
        Metric("only_float", "float", ("job",), (5, 20)),
        Metric("only_hist", "hist", ("job",), (5, 20)),
    ], [
        Series("blend", {"job": "x", "z": "1"}, blend(lambda s: s % 10 >= 5)),
        Series("blend", {"job": "x", "z": "2"}, blend(lambda s: s % 2 == 0, stale=(20000,))),
        Series("blend", {"job": "y", "z": "3"}, blend(lambda s: s < 20)),
        Series("blend", {"job": "y", "z": "4"}, blend(lambda s: s >= 25, first=3000, level=5)),
        Series("only_float", {"job": "x"}, blend(lambda s: False)),
        Series("only_float", {"job": "y"}, blend(lambda s: False, first=10000)),
        Series("only_hist", {"job": "x"}, blend(lambda s: True)),
        Series("only_hist", {"job": "y"}, blend(lambda s: True, last=22000)),
    ]


def info():
    a, b, c = ({"job": "j", "instance": instance} for instance in "abc")

    def ones(first, last, step=1000):
        return [number(t, 1.0) for t in seconds(first, last, step)]

    return [
        Metric("work_total", "counter", ("job", "instance", "path", "version"), (3, 9, 40)),
        Metric("heat", "hist", ("job", "instance"), (5,)),
        Metric("target_info", "float", ("job", "instance", "version", "os"), (1,)),
        Metric("build_info", "float", ("job", "instance", "rev", "os"), (1,)),
    ], [
        Series("work_total", a | {"path": "/x"}, [number(t, t / 500) for t in seconds(0, 40000)]),
        Series("work_total", a | {"path": "/y"}, [number(t, t / 100) for t in seconds(0, 20000)]),
        Series("work_total", b | {"path": "/x"}, [number(t, 3.0) for t in seconds(8000, 40000)]),
        Series("work_total", c | {"path": "/x", "version": "own"}, [number(t, 9.0) for t in seconds(0, 40000)]),
        Series("heat", a, [histogram(t, {0: t // 1000 + 1}) for t in seconds(0, 40000)]),
        Series("target_info", a | {"version": "1", "os": "linux"}, ones(0, 15000)),
        Series("target_info", a | {"version": "2", "os": "linux"}, ones(16000, 40000)),
        Series("target_info", b | {"version": "1"}, ones(0, 40000, 3000)),
        Series("target_info", c | {"version": "3", "os": "bsd"}, ones(0, 40000)),
        Series("build_info", a | {"rev": "r1", "os": "other"}, ones(0, 40000)),
        Series("build_info", b | {"rev": "r2"}, [*ones(12000, 24000), number(25000, None)]),
    ]


def labels():
    def line(level, slope, first=0, last=40000, step=1000):
        return [number(t, level + slope * t / 1000) for t in seconds(first, last, step)]

    return [
        Metric("disk", "float", ("node", "dev", "env", "__type__", "my.label"), (3, 7, 20)),
        Metric("node_meta", "float", ("node", "rack"), (1, 2)),
        Metric("disk_total", "counter", ("node", "__type__"), (30,)),
    ], [
        Series("disk", {"node": "n1", "dev": "a", "env": "prod"}, line(1, 1)),
        Series("disk", {"node": "n1", "dev": "b"}, line(5, 0)),
        Series("disk", {"node": "n2", "env": "test"}, line(100, -2)),
        Series("disk", {"dev": "c"}, line(3, 0.5, first=7000, last=30000)),
        Series("disk", {"node": "n3", "__type__": "gauge", "__unit__": "bytes"}, line(7, 0)),
        Series("disk", {"node": "n3", "my.label": "v 1"}, line(9, 1, step=2000)),
        Series("node_meta", {"node": "n1", "rack": "r1"}, line(1, 0)),
        Series("node_meta", {"node": "n2", "rack": "r1"}, line(1, 0, first=5000)),
        Series("node_meta", {"node": "n3", "rack": "r2"}, line(2, 0, last=20000)),
        Series("disk_total", {"node": "n1", "__type__": "counter"}, line(0, 3)),
    ]


def netdata():
    def dimension(level, swing, first=0, last=40000):
        return [number(NOW + t, level + swing * (t // 1000 * 11 % 10) / 10) for t in seconds(first, last)]

    cpu = [("user", "h1", (20, 10)), ("system", "h1", (5, 3)), ("iowait", "h1", (0, 1, 12000)),
           ("user", "h2", (60, 30)), ("system", "h2", (10, 0, 0, 28000))]
    return [
        Metric("netdata_system_cpu", "float", ("chart", "dimension", "instance"), (5, 20, 60)),
        Metric("netdata_disk_io", "float", ("chart", "dimension", "instance"), (-50, 100)),
        Metric("netdata_info", "float", ("instance", "version"), (1,)),
    ], [
        *(Series("netdata_system_cpu", {"chart": "system.cpu", "dimension": name, "instance": instance},
                 dimension(*shape)) for name, instance, shape in cpu),
        Series("netdata_disk_io", {"chart": "disk.sda", "dimension": "reads", "instance": "h1"}, dimension(100, 50)),
        Series("netdata_disk_io", {"chart": "disk.sda", "dimension": "writes", "instance": "h1"}, dimension(-40, -20)),
        Series("netdata_info", {"instance": "h1", "version": "v2"}, dimension(1, 0)),
        Series("netdata_info", {"instance": "h2", "version": "v1"}, dimension(1, 0)),
    ]


def dataset(maker, base=0):
    metrics, series = maker()
    return Dataset(maker.__name__, tuple(metrics), tuple(series), base, wire(series))


DATASETS = {made.name: made for made in (
    *map(dataset, (counters, gauges, uneven, special, hist_int, hist_float, hist_custom, classic, mixed, info, labels)),
    dataset(netdata, NOW))}
