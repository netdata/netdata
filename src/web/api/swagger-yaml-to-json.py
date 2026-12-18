#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Generate netdata-swagger.json from netdata-swagger.yaml.

The YAML file is the source of truth. Edit it, then run this script to
regenerate the JSON copy. With --check, nothing is written and the exit
status is non-zero when the committed JSON is out of date.
"""

import argparse
import json
import sys
from pathlib import Path

import yaml

HERE = Path(__file__).resolve().parent
YAML_PATH = HERE / "netdata-swagger.yaml"
JSON_PATH = HERE / "netdata-swagger.json"


class StrictLoader(yaml.SafeLoader):
    """SafeLoader that rejects duplicate and non-string mapping keys."""


def _construct_mapping(loader, node, deep=False):
    loader.flatten_mapping(node)
    mapping = {}
    for key_node, value_node in node.value:
        key = loader.construct_object(key_node, deep=deep)
        if not isinstance(key, str):
            raise yaml.constructor.ConstructorError(
                None, None, f"non-string key {key!r} (quote it)", key_node.start_mark)
        if key in mapping:
            raise yaml.constructor.ConstructorError(
                None, None, f"duplicate key {key!r}", key_node.start_mark)
        mapping[key] = loader.construct_object(value_node, deep=deep)
    return mapping


StrictLoader.add_constructor(
    yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG, _construct_mapping)


def render() -> bytes:
    with YAML_PATH.open(encoding="utf-8") as f:
        spec = yaml.load(f, Loader=StrictLoader)
    text = json.dumps(spec, indent=2, ensure_ascii=False, allow_nan=False) + "\n"
    return text.encode("utf-8")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--check", action="store_true",
                        help="fail if the JSON file is not up to date")
    args = parser.parse_args()

    try:
        data = render()
    except yaml.YAMLError as e:
        print(f"{YAML_PATH.name}: {e}", file=sys.stderr)
        return 1

    if args.check:
        if JSON_PATH.read_bytes() != data:
            print(f"{JSON_PATH.name} is out of date: run {Path(__file__).name}", file=sys.stderr)
            return 1
        return 0

    JSON_PATH.write_bytes(data)
    return 0


if __name__ == "__main__":
    sys.exit(main())
