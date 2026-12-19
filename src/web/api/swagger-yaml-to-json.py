#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Generate netdata-swagger.json from netdata-swagger.yaml."""
# The YAML file is the source of truth. Edit it, then run this script to
# regenerate the JSON copy. With --check, nothing is written and the exit
# status is non-zero when the committed JSON is out of date. Requires PyYAML.

import argparse
import json
import re
import sys
from pathlib import Path

try:
    import yaml
except ImportError:
    sys.exit("PyYAML is required: pip install pyyaml")

HERE = Path(__file__).resolve().parent
YAML_PATH = HERE / "netdata-swagger.yaml"
JSON_PATH = HERE / "netdata-swagger.json"

BOOL_TAG = "tag:yaml.org,2002:bool"
INT_TAG = "tag:yaml.org,2002:int"
FLOAT_TAG = "tag:yaml.org,2002:float"
TIMESTAMP_TAG = "tag:yaml.org,2002:timestamp"


class StrictLoader(yaml.SafeLoader):
    """
    SafeLoader with plain JSON-like scalars, rejecting duplicate and non-string keys.

    PyYAML follows YAML 1.1, where plain `yes`, `no`, `on`, `off`, `012`, `1:20` and
    `2026-01-01` become booleans, numbers and dates. Here only `true`/`false`,
    `null`/`~`, decimal integers and plain floats are typed; everything else
    (including `0x10` and `0o12`) stays a string.
    """


StrictLoader.yaml_implicit_resolvers = {
    first: [(tag, regexp) for tag, regexp in resolvers
            if tag not in (BOOL_TAG, INT_TAG, FLOAT_TAG, TIMESTAMP_TAG)]
    for first, resolvers in yaml.SafeLoader.yaml_implicit_resolvers.items()
}
StrictLoader.add_implicit_resolver(
    BOOL_TAG, re.compile(r"^(?:true|True|TRUE|false|False|FALSE)$"), list("tTfF"))
StrictLoader.add_implicit_resolver(
    INT_TAG, re.compile(r"^[-+]?\d+$", re.ASCII), list("-+0123456789"))
StrictLoader.add_implicit_resolver(
    FLOAT_TAG,
    re.compile(r"^(?:[-+]?(?:\.\d+|\d+(?:\.\d*)?)(?:[eE][-+]?\d+)?"
               r"|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$", re.ASCII),
    list("-+.0123456789"))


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
# YAML 1.1 reads a leading 0 as octal; YAML 1.2 reads it as decimal.
StrictLoader.add_constructor(
    INT_TAG, lambda loader, node: int(loader.construct_scalar(node), 10))


def render() -> bytes:
    with YAML_PATH.open(encoding="utf-8") as f:
        loader = StrictLoader(f)
        try:
            spec = loader.get_single_data()
        finally:
            loader.dispose()
    if not isinstance(spec, dict) or "openapi" not in spec:
        raise ValueError("not an OpenAPI document (no top-level 'openapi' key)")
    text = json.dumps(spec, indent=2, ensure_ascii=False, allow_nan=False) + "\n"
    return text.encode("utf-8")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.strip().splitlines()[0])
    parser.add_argument("--check", action="store_true",
                        help="fail if the JSON file is not up to date")
    args = parser.parse_args()

    try:
        data = render()
        if args.check:
            if not JSON_PATH.exists() or JSON_PATH.read_bytes() != data:
                print(f"{JSON_PATH.name} is out of date: run {Path(__file__).name}", file=sys.stderr)
                return 1
            return 0
        JSON_PATH.write_bytes(data)
    except (yaml.YAMLError, TypeError, ValueError, OSError) as e:
        print(f"{YAML_PATH.name}: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
