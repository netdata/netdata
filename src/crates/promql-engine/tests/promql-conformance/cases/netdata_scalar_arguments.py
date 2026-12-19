"""Cross scalar-argument positions with typed scalar-producing paths: a fixed sample, as a case list."""
import gzip
import hashlib
import json

import reference_json
from netdata_nesting import AGGREGATES, aggregate, call, functions


VECTOR = 'fixture_http{netdata_dimension_id="gauge"}'
MATRIX = VECTOR + "[4s]"
ARITHMETIC = "+ - * / % ^ atan2".split()
COMPARISONS = "== != < <= > >=".split()
TRIMS = [">/", "</"]
CONSUMER = "{operand}"


def positions():
    for name, (types, _) in functions().items():
        if "Scalar" not in types:
            continue
        arguments = [{"Vector": VECTOR, "Matrix": MATRIX, "String": '"q"', "Scalar": "0.5"}[t]
                     for t in types]
        if name == "histogram_quantiles":
            # Between one and ten quantiles are allowed. Exercise every position at each width.
            for count in range(1, 11):
                for slot in range(count):
                    qs = [str((i + 1) / 12) for i in range(count)]
                    qs[slot] = CONSUMER
                    yield f"{name}-{count}-{slot + 1}", f'{name}({VECTOR}, "q", {", ".join(qs)})'
        else:
            for index, typ in enumerate(types):
                if typ == "Scalar":
                    args = arguments.copy()
                    args[index] = CONSUMER
                    yield f"{name}-{index + 1}", f'{name}({", ".join(args)})'
    for name in ("limitk", "limit_ratio", "topk", "bottomk", "quantile"):
        yield name, f"{name}({CONSUMER}, {VECTOR})"
    for op in ARITHMETIC + TRIMS + COMPARISONS + [op + " bool" for op in COMPARISONS]:
        for side, (left, right) in enumerate(((CONSUMER, VECTOR), (VECTOR, CONSUMER))):
            yield f"binary-{op}-{side}", f"({left}) {op} ({right})"


def scalar_wrappers():
    yield "paren", "({})"
    yield "negate", "-({})"
    yield "plus", "+({})"
    for name in ("min_of", "max_of"):
        yield name + "-left", name + "({}, 0.5)"
        yield name + "-right", name + "(0.5, {})"
    for op in ARITHMETIC + TRIMS + [op + " bool" for op in COMPARISONS]:
        yield op + "-left", "({}) " + op + " 0.5"
        yield op + "-right", "0.5 " + op + " ({})"


def forms():
    signatures = functions()
    leaves = {"number": "0.5", "duration": "500ms", "source": f"scalar({VECTOR})",
              "source-fixed": f"scalar({VECTOR} @ 5)", "empty": 'scalar(fixture_missing)',
              "multi": 'scalar(fixture_http)'}
    for name, (args, kind) in signatures.items():
        if not args and kind == "Scalar":
            leaves[name] = name + "()"
    yield from leaves.items()
    first = list(leaves.items())
    # Each edge varies one argument. Independently sourced siblings are separate controls.
    for depth in (2, 3):
        next_level = []
        for name, pattern in scalar_wrappers():
            for label, child in first:
                row = f"{name}/{label}", pattern.format(child)
                yield row
                next_level.append(row)
        first = next_level
    for basis, vector in (("disk", VECTOR), ("memory", "vector(time())")):
        matrix = MATRIX if basis == "disk" else "(vector(time()))[4s:1s]"
        yield f"vector/{basis}", f"scalar({vector})"
        for name, (args, kind) in signatures.items():
            if kind == "Vector":
                child = call(name, vector, matrix, signatures)
                yield f"convert/{basis}/{name}", f"scalar({child})"
        for name in AGGREGATES:
            yield f"convert/{basis}/{name}", f"scalar({aggregate(name, vector)})"
        for op in ARITHMETIC + TRIMS + COMPARISONS + ["and", "or", "unless"]:
            yield f"convert/{basis}/v{op}v", f"scalar(({vector}) {op} ({vector}))"
        for name, child in positions():
            if name.startswith("binary-"):
                yield (
                    f"convert/{basis}/{name}",
                    "scalar(" + child.replace(VECTOR, vector).replace(CONSUMER, "0.5") + ")",
                )
    yield "independent/sources", f"min_of(scalar({VECTOR}), scalar(fixture_missing))"


# The full cross product has 4,074,560 requests. The list takes every STRIDE-th one in roster order (form, position,
# mode): a fixed rule, so every capture asks the same cases. STRIDE is prime, so the sample walks through every
# position and both modes.
STRIDE = 997
# The digest of the sampled requests. The roster follows the function table of src/frontend/functions.rs, so a change
# there can move the sample without changing its size; this pin makes that visible.
SAMPLE_SHA256 = "37b70d57f7b9f644a145e79e42bfa50267c898c827d4beb4c44340052f4467dd"


def roster():
    """The unique scalar forms, in order, and the consumer positions of the full cross product."""
    seen, unique = set(), []
    for label, expression in forms():
        if expression not in seen:
            seen.add(expression)
            unique.append((label, expression))
    return unique, list(positions())


def sample():
    """The sampled requests, checked against SAMPLE_SHA256."""
    unique, consumers = roster()
    requests = []
    for index in range(0, len(unique) * len(consumers) * 2, STRIDE):
        label, expression = unique[index // (len(consumers) * 2)]
        position, consumer = consumers[index // 2 % len(consumers)]
        mode = ("instant", "range")[index % 2]
        requests.append(dict(id=f"{label}:{position}:{mode}", query=consumer.replace(CONSUMER, expression),
                             profile="upstream-tests", mode=mode, time_ms=5000, start_ms=4000, end_ms=6000,
                             step_ms=1000, lookback_ms=300000, subquery_step_ms=1000))
    digest = sample_digest(requests)
    if digest != SAMPLE_SHA256:
        raise ValueError(
            f"the scalar-argument sample moved (sha256 {digest}, pinned {SAMPLE_SHA256}): the scalar forms or "
            "consumer positions changed, for example the function order of src/frontend/functions.rs. If the change "
            f'is intended, accept the new sample with SAMPLE_SHA256 = "{digest}" in netdata_scalar_arguments.py')
    return requests


def sample_digest(requests):
    return hashlib.sha256(json.dumps(requests, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def cases():
    requests = sample()
    with gzip.open(reference_json.fixture_path("netdata-composition-capture.json.gz"), "rt") as source:
        dataset = json.load(source)["datasets"]["local"]
    return [{"request": request, "dataset": dataset, "faults": {}} for request in requests]
