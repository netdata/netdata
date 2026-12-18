#!/usr/bin/env python3
"""Build the separate DESIGN §9 reference. Only Go map-to-series assembly is ordered."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import shutil

from build import directory

HERE = Path(__file__).resolve().parent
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


def build(go, cache, out):
    if subprocess.check_output([go, "version"], text=True).strip() != "go version go1.27.1 linux/amd64":
        raise ValueError("the nesting reference requires the pinned Go toolchain")
    upstream = directory(cache / "github.com/prometheus/prometheus@v0.315.0/promql")
    # Go disallows overlays inside its module cache. Build against a private
    # source copy and use a separate module file to bind the reference driver.
    source = out / "prometheus"
    shutil.copytree(upstream.parent, source, copy_function=shutil.copyfile)
    module = out / "policy.mod"
    module.write_text((HERE / "oracle/go.mod").read_text() +
                      "\nreplace github.com/prometheus/prometheus => " + json.dumps(str(source)) + "\n")
    shutil.copyfile(HERE / "oracle/go.sum", out / "policy.sum")
    replacements = {}
    for name, additions in REPLACEMENTS.items():
        path = upstream / name
        raw = path.read_bytes()
        if hashlib.sha256(raw).hexdigest() != SOURCES[name]:
            raise ValueError(f"unrecognized upstream reference {name}")
        body = raw.decode()
        for boundary, statement in additions:
            if body.count(boundary) != 1:
                raise ValueError(f"ambiguous map assembly in {name}")
            body = body.replace(boundary, statement)
        target = out / name
        target.write_text(body)
        replacements[str(source / "promql" / name)] = str(target)
    overlay = out / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replacements}))
    env = os.environ | dict(GOMODCACHE=str(cache), GOPROXY="off", GOSUMDB="off", GOWORK="off",
                            GOTOOLCHAIN="local", GOAMD64="v1")
    subprocess.run([go, "build", "-mod=readonly", "-modfile", module, "-p", "4", "-overlay", overlay, "-o",
                    out / "policy-oracle", "."], cwd=HERE / "oracle", env=env, check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go", type=Path)
    parser.add_argument("module_cache", type=directory)
    parser.add_argument("output_directory", type=directory)
    parser.add_argument("--capture-with", type=Path, metavar="UNMODIFIED_ORACLE",
                        help="also capture the full grid against both executables")
    args = parser.parse_args()
    build(args.go.resolve(strict=True), args.module_cache, args.output_directory)

    if args.capture_with:
        from netdata_nesting import capture_references
        capture_references(args.capture_with.resolve(strict=True),
                           args.output_directory / "policy-oracle", args.output_directory / "capture")
