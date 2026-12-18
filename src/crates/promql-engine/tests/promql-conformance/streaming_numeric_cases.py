"""Typed streaming numeric windows: 96 range queries whose Prometheus answers are declared by hand."""
import base64
from dataclasses import dataclass

from compare import checked_results, labels
from info_cases import bits, series


STALE = "7ff0000000000002"
PROFILES = ("server-default", "upstream-tests")
INVALID_QUANTILES = {"-1": float("-inf"), "2": float("inf"), "NaN": "7ff8000000000001"}


@dataclass(frozen=True)
class Outcome:
    points: tuple[tuple[int, str], ...] = ()
    warnings: tuple[str, ...] = ()
    infos: tuple[str, ...] = ()
    error: tuple[str, str, str] | None = None


def mixed_info(column):
    return ('PromQL info: ignored histograms in a range containing both floats and histograms '
            f'for metric name "mixed" (1:{column})',)


def factor_error(factor, parameter, value):
    return ("execution", "*errors.errorString",
            f"invalid {factor} factor. Expected: 0 < {parameter} < 1, got: {value}")


def declared():
    """The list and, per case, the answer Prometheus is expected to give."""
    rows, requests, outcomes = [], [], {}

    def add_series(name, points):
        labels = {"__name__": name, "job": "worker", "__unit__": "s"}
        rows.append(series(labels, [(t * 1000, value, kind) for t, value, kind in points]))

    def floats(name, values):
        add_series(name, [(t, value, "float") for t, value in enumerate(values, 1)])

    def add(query, values=(), *, profiles=PROFILES, clock=(3000, 6000), **checks):
        start, end = clock
        outcome = Outcome(points=tuple((start + index * 1000, value if isinstance(value, str) else bits(value))
                                       for index, value in enumerate(values)), **checks)
        for profile in profiles:
            ident = f"numeric-{len(requests)}"
            requests.append({"id": ident, "query": query, "profile": profile, "mode": "range",
                             "start_ms": start, "end_ms": end, "step_ms": 1000})
            outcomes[ident] = outcome

    floats("line", (9, 11, 13, STALE))
    mixed = [(1, 1, "histogram"), (2, 11, "float"), (3, 2, "float_histogram"),
             (4, STALE, "float_histogram")]
    add_series("mixed", mixed)
    add_series("hist", mixed[:1])

    for metric in ("line", "mixed", "hist"):
        matrix = f"{metric}[3s]"
        for q, line_values in (
            ("0", (9, 11, 13)), (".25", (10, 11.5, 13)), (".5", (11, 12, 13)),
            (".75", (12, 12.5, 13)), ("1", (13, 13, 13)),
            *((q, (value,) * 3) for q, value in INVALID_QUANTILES.items()),
        ):
            values, warnings = (), ()
            if metric != "hist":
                values = line_values if metric == "line" else (INVALID_QUANTILES.get(q, 11),) * 2
                if q in INVALID_QUANTILES:
                    warnings = (f"PromQL warning: quantile value should be between 0 and 1, got {q} (1:20)",)
            add(f"quantile_over_time({q},{matrix})", values, warnings=warnings,
                infos=mixed_info(20) if metric == "mixed" else ())

        for query, values, column, experimental in (
            (f"deriv({matrix})", (2, 2), 7, False),
            (f"predict_linear({matrix},15)", (43, 45), 16, False),
            (f"predict_linear({matrix},-2)", (9, 11), 16, False),
            (f"mad_over_time({matrix})", (2, 1, 0), 15, True),
            (f"double_exponential_smoothing({matrix},.5,.5)", (13, 13), 30, True),
        ):
            mad = query.startswith("mad_over_time")
            add(query, values if metric == "line" else (0, 0) if metric == "mixed" and mad else (),
                profiles=PROFILES[1:] if experimental else PROFILES,
                infos=mixed_info(column) if metric == "mixed" else ())
        add(f"double_exponential_smoothing({matrix},0,.5)", profiles=PROFILES[1:],
            error=factor_error("smoothing", "sf", "0.000000"))

    # Insertion-sized and larger original-bit tie cases.
    zeroes = (-1., -0., -0., -0., -0., -0., 0., 0., 0., 0., 1., 2., 3.)
    for count, nan in ((12, "fff8000000000015"), (13, "fff8000000000011")):
        floats(f"zero{count}", zeroes[:count])
        floats(f"nan{count}", [f"{0xFFF0000000000010 + i:016x}" if i % 2 else i for i in range(1, count + 1)])
        for kind, value in (("zero", -0.), ("nan", nan)):
            tick = count * 1000
            add(f"quantile_over_time(.25,{kind}{count}[{count}s])", (value,), clock=(tick, tick))

    # The range end is off-grid. PredictLinear uses each emitted tick as its intercept clock.
    add("predict_linear(line[3s],15)", (44, 46), clock=(3500, 5200))
    floats("nonlinear", (3, 5, 4, 8))
    add("double_exponential_smoothing(nonlinear[4s],.5,.5)", (7.375, 5.5), profiles=PROFILES[1:],
        clock=(4000, 5500))
    add("abs(deriv(mixed[3s]))", profiles=PROFILES[:1], infos=mixed_info(11))
    add("abs(quantile_over_time(.75,line[3s]))", (12, 12.5, 13), profiles=PROFILES[:1])
    add("quantile_over_time(NaN,missing[3s])")
    floats("stale", (STALE,) * 4)
    add("double_exponential_smoothing(stale[3s],0,.5)", profiles=PROFILES[1:])
    add("double_exponential_smoothing(missing[3s],.5,1)", profiles=PROFILES[1:])
    add("double_exponential_smoothing(line[3s],.5,1)", profiles=PROFILES[1:],
        error=factor_error("trend", "tf", "1.000000"))
    add("double_exponential_smoothing(line[3s],-0,.5)", profiles=PROFILES[1:],
        error=factor_error("smoothing", "sf", "-0.000000"))
    for name, args in (("mad_over_time", "line[3s]"),
                       ("double_exponential_smoothing", "line[3s],.5,.5")):
        add(f"{name}({args})", profiles=PROFILES[:1],
            error=("construction", "parser.ParseErrors",
                   f'1:1: parse error: function "{name}" is not enabled'))
    return {"id": "streaming-numeric", "dataset": {"schema_version": 1, "series": rows},
            "requests": requests}, outcomes


def cases():
    return [declared()[0]]


def check_original(original, requests, outcomes):
    failures = {}
    for row in original["results"]:
        outcome = outcomes[row["id"]]
        kind = "error" if outcome.error else "matrix"
        points = tuple((point["time_ms"], point.get("float"))
                       for result in row["rows"] for point in result["points"])
        expected_labels = [((b"job", b"worker"),)] if outcome.points else []
        warnings, infos = (tuple(base64.b64decode(message).decode() for message in row[key])
                           for key in ("warnings", "infos"))
        error = row.get("error")
        observed_error = (error["phase"], error["type"], base64.b64decode(error["message"]).decode()) if error else None
        if (row["kind"], points, list(map(labels, row["rows"])), warnings, infos, observed_error) != (
                kind, outcome.points, expected_labels, outcome.warnings, outcome.infos, outcome.error):
            failures[row["id"]] = row
    return failures


def checked_answers(document):
    """Prometheus's answers must be the hand-declared ones this list was built around."""
    checked_results(document)
    group, outcomes = declared()
    if [result["id"] for result in document["results"]] != [request["id"] for request in group["requests"]]:
        raise ValueError("streaming numeric answer roster changed")
    failures = check_original(document, group["requests"], outcomes)
    if failures:
        raise ValueError(f"Prometheus's answers differ from the declared ones: {sorted(failures)}")
