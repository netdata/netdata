"""Complete complementary selector queries for validated original declarations."""
from copy import deepcopy
import json
import os
from pathlib import Path
import subprocess
from typing import NamedTuple

from build import scratch_root, tool_path
from info_cases import series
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
