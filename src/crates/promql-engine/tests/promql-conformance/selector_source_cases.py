"""Complete complementary selector queries for validated original declarations."""
from copy import deepcopy
import json
import os
from pathlib import Path
import subprocess
from typing import NamedTuple

from build import scratch_root, tool_path
from compare import checked_results, compare
from info_cases import series
from query import checked_candidate_packets
from regex_reference import PROMETHEUS_COMMIT, keys
from utf8_work_cases import _quote


class Pair(NamedTuple):
    identity: str
    pattern: bytes
    subject: bytes
    matches: bool


class Panel:
    def __init__(self, dataset_id, metric_name, pair_factory):
        self.dataset_id = dataset_id
        self.metric_name = metric_name
        self.pair_factory = pair_factory

    def cases(self):
        records, requests, results = [], [], []
        pairs = list(self.pair_factory())
        if len({pair.identity for pair in pairs}) != len(pairs):
            raise ValueError("duplicate source pair ID")
        for ordinal, pair in enumerate(pairs):
            case_id = f"{ordinal:03d}"
            record = series({"__name__": self.metric_name, "case_id": case_id,
                             "subject": pair.subject}, [(1000, ordinal + 1, "float")])
            records.append(record)
            for operator in ("=~", "!~"):
                ident = f"{self.dataset_id}:{pair.identity}:{operator}"
                query = (f"{self.metric_name}{{case_id={_quote(case_id.encode())},"
                         f"subject{operator}{_quote(pair.pattern)}}}")
                requests.append({"id": ident, "query": query, "profile": "server-default",
                                 "mode": "instant", "time_ms": 1000, "start_ms": 0,
                                 "end_ms": 0, "step_ms": 1000, "lookback_ms": 300000,
                                 "subquery_step_ms": 60000})
                accepted = pair.matches if operator == "=~" else not pair.matches
                results.append({"id": ident, "kind": "vector", "warnings": [], "infos": [],
                                "rows": [deepcopy(record)] if accepted else []})
        return {"schema_version": 1, "series": records}, requests, {"schema_version": 1, "results": results}

    def validate_generated(self, dataset, requests):
        expected_dataset, expected_requests, _ = self.cases()
        if dataset != expected_dataset or requests != expected_requests:
            raise ValueError("generated selector dataset or request identity changed")

    def comparison(self, expected, actual):
        _, requests, _ = self.cases()
        checked_results(actual)
        if [row["id"] for row in actual["results"]] != [row["id"] for row in requests]:
            raise ValueError("selector result IDs are missing, extra or reordered")
        report = compare(expected, actual, [{"id": row["id"], "ordered": True, "exact_numeric": True}
                                            for row in requests])
        if not report["semantic_pass"] or not report["bitwise_pass"]:
            raise ValueError("complete selector results differ: " + json.dumps(report))
        return report

    def validate_original(self, data):
        expected_header = {"schema_version": 1, "reference": "github.com/prometheus/prometheus@v0.315.0",
                           "commit": PROMETHEUS_COMMIT, "go_version": "go1.27.1", "go_arch": "amd64",
                           "go_os": "linux", "unicode_version": "17.0.0"}
        keys(data, (*expected_header, "results"))
        if ({key: data[key] for key in expected_header} != expected_header
                or type(data["schema_version"]) is not int):
            raise ValueError("selector original runtime attribution changed")
        _, _, expected = self.cases()
        return self.comparison(expected, {"schema_version": 1, "results": data["results"]})

    def compare_candidate(self, original, packets):
        self.validate_original(original)
        _, requests, _ = self.cases()
        if (len(packets) != len(requests) + 1 or packets[0] != {"dataset_id": self.dataset_id}
                or [row.get("id") for row in packets[1:]] != [row["id"] for row in requests]):
            raise ValueError("selector candidate packet roster changed")
        actual = checked_candidate_packets(packets, [{"id": self.dataset_id, "requests": requests}],
                                           "selector source examples")
        return self.comparison({"schema_version": 1, "results": original["results"]}, actual)


HERE = Path(__file__).resolve().parent
# What capture/selector_prefix_sources.go reads for each panel: the original test tables (no name: the prefix table).
EXTRACTIONS = {"selector_prefix_cases": (), "selector_suffix_cases": ("TestStringMatcherFromRegexp_LiteralSuffix",
                                                                     "TestStringMatcherFromRegexp_Quest")}


def check_sources(upstream):
    """Both panels' committed input ledgers equal what the Go extractor reads from the pinned Prometheus sources."""
    from importlib import import_module

    from verdict import Verdict

    env = os.environ.copy()
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off", GOWORK="off", GOFLAGS="",
               GOCACHE=str(scratch_root("go-build")))
    failing = []
    for module, tables in EXTRACTIONS.items():
        extractor = HERE / "capture/selector_prefix_sources.go"
        command = [tool_path("go", env), "run", str(extractor), str(upstream), *tables]
        done = subprocess.run(command, cwd=HERE, env=env, capture_output=True, timeout=1800, check=False)
        if done.returncode:
            raise RuntimeError(f"the selector extractor failed ({done.returncode}): "
                               f"{done.stderr.decode(errors='replace')}")
        try:
            import_module(module).validate_extraction(json.loads(done.stdout))
        except ValueError as difference:
            print(f"{module}: {difference}", flush=True)
            failing.append(module)
    return Verdict(cases=len(EXTRACTIONS), failing=tuple(failing))
