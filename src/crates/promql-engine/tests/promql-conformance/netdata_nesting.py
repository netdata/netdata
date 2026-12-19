"""Generate typed aggregate/function/operator compositions on fixed single- and multi-series inputs."""
import reference_json

from itertools import product
from pathlib import Path
import random
import re

from verdict import Verdict

HERE = Path(__file__).resolve().parent
AGGREGATES = "sum avg min max count group stddev stdvar topk bottomk quantile count_values limitk limit_ratio".split()
BINARY = "+ - * / % ^ atan2 == != < > <= >= >/ </ and or unless".split()
SHAPES = {"local": 'fixture_http{netdata_dimension_id="gauge"}', "fleet": "fixture_http"}
SEED = 67371
# The oracle binary the stored nesting capture was made with; the replay checks that the capture names it.
# refresh.py nesting prints the value for a new capture.
ORACLE_SHA256 = "28f31b32475f05ca6ff47e9dc79a65df4811155fec8d80c4eab8e266d76e7f62"


def functions():
    source = (Path(__file__).resolve().parents[2] / "src/frontend/functions.rs").read_text()
    signatures = re.findall(r'name: "(\w+)",\s+arguments: &\[([^\]]*)\],\s+variadic: -?\d+,'
                            r'\s+return_type: ValueType::(\w+)', source)
    if len(signatures) != source.count('name: "'):
        raise ValueError("unrecognized function signature")
    return {name: (re.findall(r'ValueType::(\w+)', args), result)
            for name, args, result in signatures}


def aggregate(name, vector):
    parameter = {"topk": "1, ", "bottomk": "1, ", "limitk": "1, ", "limit_ratio": "0.5, ",
                 "count_values": '"value", ', "quantile": "0.5, "}.get(name, "")
    return f"{name} by (netdata_dimension_id) ({parameter}{vector})"


def call(name, vector, matrix, signatures):
    types, kind = signatures[name]
    values = {"Vector": vector, "Matrix": matrix, "String": '"netdata_dimension_id"', "Scalar": "0.5"}
    arguments = [values[t] for t in types]
    if name == "clamp":
        arguments = [vector, "0", "100"]
    elif name == "label_replace":
        arguments = [vector, '"copy"', '"$1"', '"netdata_dimension_id"', '"(.*)"']
    elif name == "label_join":
        arguments = [vector, '"copy"', '"/"', '"netdata_dimension_id"']
    elif name == "info":
        arguments = [vector]
    elif name == "histogram_quantiles":
        arguments = [vector, '"q"', "0.5", "0.9"]
    elif name == "histogram_fraction":
        arguments = ["0", "1", vector]
    elif name in ("vector", "max_of", "min_of"):
        arguments[0] = f"scalar({vector})"
    expression = f"{name}({', '.join(arguments)})"
    return f"vector({expression})" if kind == "Scalar" else expression


def cases():
    signatures = functions()
    transforms = [("function", name) for name in sorted(signatures)]
    transforms += [("binary", op) for op in BINARY] + [("unary", op) for op in ("+", "-")]
    randomizer = random.Random(SEED)
    for scope, source in SHAPES.items():
        def apply(transform, vector):
            family, name = transform
            if family == "function":
                matrix = source + "[4s]" if vector == source else f"({vector})[4s:1s]"
                return call(name, vector, matrix, signatures)
            if family == "aggregate":
                return aggregate(name, vector)
            if family == "binary":
                return f"(({vector}) {name} ({source}))"
            return f"({name}({vector}))"

        for outer, child in product(AGGREGATES, transforms + [("aggregate", name) for name in AGGREGATES]):
            yield scope, f"{scope}:{outer}:{child[0]}:{child[1]}", aggregate(outer, apply(child, source))
        choices = transforms + [("aggregate", name) for name in AGGREGATES]
        seen = set()
        full_depth = 0
        next_random_state = None
        while full_depth < 512:
            chain = tuple(randomizer.choice(choices) for _ in range(3))
            vector = source
            depth = 0
            for transform in chain:
                parent = apply(transform, vector)
                depth = depth + 1 if vector in parent else 1
                vector = parent
            if vector in seen or source not in vector:
                continue
            seen.add(vector)
            full_depth += depth == 3
            if len(seen) == 512:
                next_random_state = randomizer.getstate()
            yield scope, f"{scope}:seed-{SEED}:{len(seen)}", vector
        randomizer.setstate(next_random_state)
        # These compositions include an inner scalar with its own vector child.
        yield scope, f"{scope}:scalar-vector-time", f"{source} + scalar(vector(time()))"
        yield scope, f"{scope}:aggregate-computed-clock", f"sum(timestamp(rate({source}[4s])))"
        yield scope, f"{scope}:aggregate-negated-window", f"sum(-rate({source}[4s]))"
        yield scope, f"{scope}:aggregate-label-window", f'sum(label_replace(rate({source}[4s]),"job","y","",""))'


def requests(datasets):
    groups = {name: {"id": name, "dataset": data, "requests": []} for name, data in datasets.items()}
    for scope, ident, query in cases():
        for mode in ("instant", "range"):
            groups[scope]["requests"].append(
                dict(
                    id=f"{ident}:{mode}",
                    query=query,
                    profile="upstream-tests",
                    mode=mode,
                    time_ms=5000,
                    start_ms=4000,
                    end_ms=6000,
                    step_ms=1000,
                    lookback_ms=300000,
                    subquery_step_ms=1000,
                )
            )
    return groups


def payload_hash(value):
    import hashlib
    import json
    return hashlib.sha256(json.dumps(value, separators=(",", ":"), sort_keys=True).encode()).hexdigest()


def pack(groups, entries, ordered, stock_hash, policy_hash):
    from upstream_inventory import REFERENCE
    rows = {}
    for entry in entries:
        request = entry["request"]
        ident = request["id"]
        original = entry["result"]
        policy = ordered[ident]
        if policy["id"] != ident or original["id"] != ident or ident in rows:
            raise ValueError(f"unbound reference result {ident}")
        rows[ident] = [entry["exact_numeric"], original]
        if policy != original:
            rows[ident].append(policy)
    return dict(reference=REFERENCE, raw_executable=stock_hash, insertion_executable=policy_hash,
                input_sha256=payload_hash(groups), results=rows)


def reference(oracle, group, task):
    """Ask the plain oracle about one {id, dataset, requests} group; its answers as qualify_outputs entries."""
    import json
    import subprocess

    from compare import checked_results
    from histogram_reference import COMMIT, MODULE

    name = group["id"]
    dataset, requests = (task / f"{name}-{key}.json" for key in ("dataset", "requests"))
    for path, value in ((dataset, group["dataset"]), (requests, group["requests"])):
        path.write_text(json.dumps(value, indent=2, allow_nan=False) + "\n")
    run = subprocess.run([oracle, dataset, requests], capture_output=True, timeout=600, check=True)
    (task / f"{name}-reference.json").write_bytes(run.stdout)
    (task / f"{name}-reference.stderr").write_bytes(run.stderr)
    document = json.loads(run.stdout)
    checked_results(document)
    attribution = {"commit": COMMIT, "reference": MODULE, "go_version": "go1.27.1",
                   "go_os": "linux", "go_arch": "amd64", "unicode_version": "17.0.0"}
    if (any(document.get(key) != value for key, value in attribution.items())
            or [row["id"] for row in document["results"]] != [row["id"] for row in group["requests"]]):
        raise ValueError("oracle attribution or result roster changed")
    return [{"request": req, "result": result, "source_command": {"ordered": False}, "exact_numeric": True}
            for req, result in zip(group["requests"], document["results"], strict=True)]


# The insertion-order oracle: the pinned engine with every Go map that assembles a result read in first-insertion
# order, so its answers are reproducible where the unmodified oracle's depend on map iteration order.
SOURCES = {
    "engine.go": "e535d8ed656d73e922d0991739d7bf9e33807da782e767d56e4892fba98ea24a",
    "info.go": "5cb2a561c95b7cfd1b2d5904c185569607fb9da7c6525f2e1b4af2470833f459",
}
# Track first insertion at each map, retaining Go's original sample and diagnostic code.
REPLACEMENTS = {
    "engine.go": [
        (
            "seriess := make(map[uint64]seriesAndTimestamp, biggestLen)",
            "var firstSeen []uint64\n\tseriess := make(map[uint64]seriesAndTimestamp, biggestLen)",
        ),
        (
            "ss = seriesAndTimestamp{Series{Metric: sample.Metric",
            "firstSeen = append(firstSeen, h)\n\t\t\t\tss = seriesAndTimestamp{Series{Metric: sample.Metric",
        ),
        (
            "for _, ss := range seriess {\n\t\tmat = append(mat, ss.Series)",
            "for _, h := range firstSeen {\n\t\tmat = append(mat, seriess[h].Series)",
        ),
        ("var seriess map[uint64]Series", "var firstSeen []uint64\n\tvar seriess map[uint64]Series"),
        ("seriesToResult, groups, enh, seriess)", "seriesToResult, groups, enh, seriess, &firstSeen)"),
        (
            "enh *EvalNodeHelper, seriess map[uint64]Series) (Matrix",
            "enh *EvalNodeHelper, seriess map[uint64]Series, firstSeen *[]uint64) (Matrix",
        ),
        (
            "ss = Series{Metric: lbls, DropName: dropName}",
            "*firstSeen = append(*firstSeen, hash)\n\t\t\t\tss = Series{Metric: lbls, DropName: dropName}",
        ),
        (
            "for _, ss := range seriess {\n\t\t\tresult = append(result, ss)",
            "for _, h := range firstSeen {\n\t\t\tresult = append(result, seriess[h])",
        ),
        ("result := map[uint64]*groupCount{}", "var firstSeen []uint64\n\tresult := map[uint64]*groupCount{}"),
        (
            "result[groupingKey] = &groupCount{",
            "firstSeen = append(firstSeen, groupingKey)\n\t\t\tresult[groupingKey] = &groupCount{",
        ),
        ("for _, aggr := range result {", "for _, h := range firstSeen {\n\t\taggr := result[h]"),
    ],
    "info.go": [
        (
            "seriess := make(map[uint64]seriesAndTimestamp, biggestLen)",
            "var firstSeen []uint64\n\tseriess := make(map[uint64]seriesAndTimestamp, biggestLen)",
        ),
        (
            "ss = seriesAndTimestamp{Series{Metric: sample.Metric",
            "firstSeen = append(firstSeen, h)\n\t\t\t\tss = seriesAndTimestamp{Series{Metric: sample.Metric",
        ),
        ("for _, ss := range seriess {", "for _, h := range firstSeen {\n\t\tss := seriess[h]"),
    ],
}


def insertion_oracle(go, mod_cache, output):
    """Build the insertion-order oracle below `output` (a private copy of the pinned sources) and return it."""
    import hashlib
    import json
    import os
    import shutil
    import subprocess

    from build import directory, scratch_root

    output, cache = directory(output), directory(mod_cache)
    if subprocess.check_output([go, "version"], text=True, timeout=600).strip() != "go version go1.27.1 linux/amd64":
        raise ValueError("the nesting reference requires the pinned Go toolchain")
    upstream = directory(cache / "github.com/prometheus/prometheus@v0.315.0/promql")
    # Go disallows overlays inside its module cache. Build against a private source copy and use a separate module
    # file to bind the reference driver.
    source = output / "prometheus"
    shutil.copytree(upstream.parent, source, copy_function=shutil.copyfile)
    module = output / "policy.mod"
    module.write_text((HERE / "oracle/go.mod").read_text()
                      + "\nreplace github.com/prometheus/prometheus => " + json.dumps(str(source)) + "\n")
    shutil.copyfile(HERE / "oracle/go.sum", output / "policy.sum")
    replacements = {}
    for name, additions in REPLACEMENTS.items():
        raw = (upstream / name).read_bytes()
        if hashlib.sha256(raw).hexdigest() != SOURCES[name]:
            raise ValueError(f"unrecognized upstream reference {name}")
        body = raw.decode()
        for boundary, statement in additions:
            if body.count(boundary) != 1:
                raise ValueError(f"ambiguous map assembly in {name}")
            body = body.replace(boundary, statement)
        target = output / name
        target.write_text(body)
        replacements[str(source / "promql" / name)] = str(target)
    overlay = output / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replacements}))
    env = os.environ | dict(GOMODCACHE=str(cache), GOCACHE=str(scratch_root("go-build")), GOPROXY="off",
                            GOSUMDB="off", GOWORK="off", GOTOOLCHAIN="local", GOAMD64="v1")
    # -buildvcs=false, as for the plain oracle: the program does not embed the git revision, so its digest does not
    # change with every commit.
    subprocess.run([go, "build", "-mod=readonly", "-modfile", module, "-p", "4", "-buildvcs=false", "-overlay",
                    overlay, "-o", output / "policy-oracle", "."], cwd=HERE / "oracle", env=env, check=True,
                   timeout=1800)
    return output / "policy-oracle"


def capture(oracle, go, mod_cache, *, output):
    """Answer every generated composition with the plain oracle and the insertion-order one; the capture's bytes.

    Its raw_executable and insertion_executable name the two programs (ORACLE_SHA256 must name the first). The
    insertion oracle records the path of its private source copy, a new temporary directory, so its digest changes
    with every build; nothing checks it.
    """
    import gzip
    import hashlib
    import json
    import tempfile

    from build import directory
    from query import numeric_contracts

    def executable_hash(binary):
        with Path(binary).open("rb") as source:
            return hashlib.file_digest(source, "sha256").hexdigest()

    task = directory(tempfile.mkdtemp(prefix="nesting-capture-", dir=output))
    insertion = insertion_oracle(go, mod_cache, task)
    with gzip.open(reference_json.fixture_path("netdata-composition-capture.json.gz"), "rt") as source:
        groups = requests(json.load(source)["datasets"])
    captures = []
    for name, binary in (("original", oracle), ("insertion", insertion)):
        folder = task / name
        folder.mkdir()
        entries = []
        for group in groups.values():
            entries.extend(reference(binary, group, folder))
        captures.append(entries)
    raw, ordered = captures
    numeric_contracts(raw, oracle, task / "original")
    document = pack(groups, raw, {e["result"]["id"]: e["result"] for e in ordered},
                    executable_hash(oracle), executable_hash(insertion))
    data = json.dumps(document, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
    return gzip.compress(data, mtime=0)


def compare_captures(stored, made):
    """Compare two captures (gzip bytes): the answers that decide the replay, then the unmodified oracle's.

    The deciding answers are the exact-numeric flag and the insertion-order answer of every case. The unmodified
    oracle's answers to results assembled from a Go map (row order, which tied series a ranking keeps) vary from one
    capture to the next, so they are only counted.
    """
    import gzip
    import json

    old, new = (json.loads(gzip.decompress(data)) for data in (stored, made))

    def deciding(row):
        exact, original, *alternatives = row
        return exact, alternatives[0] if alternatives else original

    deciding_ids = sorted(ident for ident in old["results"].keys() | new["results"].keys()
                          if ident not in old["results"] or ident not in new["results"]
                          or deciding(old["results"][ident]) != deciding(new["results"][ident]))
    raw_ids = sorted(ident for ident in old["results"].keys() & new["results"].keys()
                     if old["results"][ident][1] != new["results"][ident][1])
    fields = {key: (old[key], new[key]) for key in ("reference", "input_sha256", "raw_executable",
                                                    "insertion_executable") if old[key] != new[key]}
    return {"cases": len(new["results"]), "deciding": deciding_ids, "raw": raw_ids, "fields": fields,
            "equal": not deciding_ids and not ({"reference", "input_sha256"} & fields.keys())}


def check(binary, *, page_size):
    """Replay the generated compositions through the query helper `binary` against the stored nesting capture.

    The insertion-order answers decide, and a bit difference or an answer that became an error fails too; the
    comparison with the unmodified oracle's answers is only counted in the summary.
    """
    import gzip
    import json
    from netdata_composition import execute
    from query import qualify_outputs
    from upstream_inventory import REFERENCE

    with gzip.open(reference_json.fixture_path("netdata-composition-capture.json.gz"), "rt") as source:
        groups = requests(json.load(source)["datasets"])
    with gzip.open(reference_json.fixture_path("netdata-nesting-capture.json.gz"), "rt") as source:
        capture = json.load(source)
    if (capture["reference"] != REFERENCE or capture["raw_executable"] != ORACLE_SHA256
            or capture["input_sha256"] != payload_hash(groups)):
        raise ValueError("nesting reference or generated roster changed")
    raw, policy = [], []
    for group in groups.values():
        for request in group["requests"]:
            ident = request["id"]
            exact, original, *alternatives = capture["results"][ident]
            if len(alternatives) > 1:
                raise ValueError(f"ambiguous insertion-order oracle for {ident}")
            entry = dict(request=request, result=original, exact_numeric=exact,
                         source_command={"ordered": request["query"].startswith(
                             ("sort(", "sort_desc(", "sort_by_label(", "sort_by_label_desc("))})
            raw.append(entry)
            policy.append(entry | {"result": alternatives[0] if alternatives else original})
    if len(raw) != len(capture["results"]):
        raise ValueError("reference contains stale cases")
    responses = execute(Path(binary), groups, page_size)
    original, actual = qualify_outputs(raw, responses)
    inserted, _ = qualify_outputs(policy, responses)
    lost = [e["request"]["id"] for e in raw if e["result"]["kind"] != "error"
            and actual.get(e["request"]["id"], {}).get("kind", "error") == "error"]
    decided = {"semantic_pass": inserted["semantic_pass"] and not lost,
               "bitwise_pass": inserted["bitwise_pass"] and not lost}
    return Verdict.from_report(decided, [*inserted["semantic_failures"], *inserted["open"], *lost],
                               [difference["id"] for difference in inserted["bitwise_differences"]], cases=len(raw),
                               summary={"raw_failures": len(original["semantic_failures"]),
                                        "raw_bit_differences": len(original["bitwise_differences"]),
                                        "success_to_error": len(lost)})
