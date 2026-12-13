#!/usr/bin/env python3
"""Update the bundled Collector from a tagged Contrib distribution's SPDX inventory.

Run in src/go/otel-collector with the release tag and the path to its SBOM.
"""

import argparse
import json
import re
import subprocess
from pathlib import Path


MODULE_ROOTS = (
    "go.opentelemetry.io/collector",
    "github.com/open-telemetry/opentelemetry-collector-contrib",
)
RELEASE = r"[0-9]+\.[0-9]+\.[0-9]+"


def collector_requirements():
    manifest = json.loads(subprocess.check_output(["go", "mod", "edit", "-json"]))
    return [
        dep
        for dep in manifest["Require"]
        if any(dep["Path"] == root or dep["Path"].startswith(root + "/") for root in MODULE_ROOTS)
    ]


def update(tag, sbom):
    if not re.fullmatch("v" + RELEASE, tag):
        raise ValueError(f"expected a stable Collector release tag, got {tag!r}")

    version = tag[1:]
    main = Path("main.go")
    source = main.read_text()
    pin = re.search(rf'^const collectorVersion = "({RELEASE})"$', source, re.MULTILINE)
    if not pin:
        raise ValueError("could not find the Collector release pin in main.go")
    if tuple(map(int, version.split("."))) < tuple(map(int, pin[1].split("."))):
        raise ValueError(f"refusing to downgrade the Collector from {pin[1]} to {version}")

    requirements = collector_requirements()
    current = {dep["Path"]: dep["Version"] for dep in requirements if not dep.get("Indirect")}
    if "go.opentelemetry.io/collector/otelcol" not in current:
        raise ValueError("expected the bundled Collector Go module")
    released = {}
    for package in json.loads(sbom.read_text())["packages"]:
        name = package["name"]
        if name in current:
            dep_version = package["versionInfo"]
            if name in released and released[name] != dep_version:
                raise ValueError(f"conflicting versions of {name} in the upstream release")
            released[name] = dep_version
    missing = current.keys() - released.keys()
    if missing:
        raise ValueError(f"missing from the upstream release: {', '.join(sorted(missing))}")

    if released != current:
        # A previous release can provide packages from a different parent module.
        # Let tidy resolve indirect Collector modules from the new component graph.
        edits = [f"-droprequire={dep['Path']}" for dep in requirements if dep.get("Indirect")]
        edits.extend(f"-require={name}@{version}" for name, version in released.items())
        subprocess.run(["go", "mod", "edit", *edits], check=True)
        subprocess.run(["go", "mod", "tidy"], check=True)
        resolved = {dep["Path"]: dep["Version"] for dep in collector_requirements() if not dep.get("Indirect")}
        if resolved != released:
            raise ValueError("the resolved Collector modules differ from the upstream distribution")
    if version != pin[1]:
        main.write_text(source[:pin.start(1)] + version + source[pin.end(1):])
    print(f"Bundled Collector pins match {tag} ({len(current)} direct Collector modules)")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    parser.add_argument("sbom", type=Path)
    args = parser.parse_args()
    update(args.tag, args.sbom)
