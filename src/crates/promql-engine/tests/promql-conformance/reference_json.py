"""Read conformance reference documents in their stored representation."""
import gzip
import hashlib
import json
import os
from pathlib import Path
import sys
from unittest import SkipTest

from verdict import Verdict


class MissingTestdata(SystemExit, SkipTest):
    """Skip one unittest case or exit a standalone qualification command successfully."""

    def __init__(self, message):
        super().__init__(0)
        self.args = (message,)


def fixture_path(name, *, for_capture=False):
    """Locate a large reference in the PromQL directory of netdata/testdata."""
    override = os.environ.get("NETDATA_PROMQL_TESTDATA_DIR")
    checkout = Path(__file__).resolve().parents[5] / "src/go/testdata"
    directory = Path(override) if override else checkout / "promql"
    if not directory.is_dir():
        message = (
            f"PromQL testdata missing at {directory}. Set NETDATA_PROMQL_TESTDATA_DIR to the promql directory of "
            "netdata/testdata."
        )
        if override or checkout.exists() or os.environ.get("NETDATA_PROMQL_TESTDATA_REQUIRED") == "1":
            raise FileNotFoundError(message)
        print(f"SKIP: {message}", file=sys.stderr)
        raise MissingTestdata(message)
    path = directory / name
    if not for_capture and not path.is_file():
        raise FileNotFoundError(f"Incomplete PromQL testdata checkout: missing {path}")
    return path


def load(path):
    path = Path(path)
    if path.suffix == ".gz":
        with gzip.open(path, "rt", encoding="utf-8") as source:
            return json.load(source)
    return json.loads(path.read_bytes())


def store(path, document):
    data = (json.dumps(document, indent=2) + "\n").encode()
    Path(path).write_bytes(gzip.compress(data, compresslevel=9, mtime=0))


def verify_digests():
    """Check every test data file pinned in testdata.sha256 against its digest; a changed file fails by name."""
    pins = [pin.split() for pin in Path(__file__).with_name("testdata.sha256").read_text().splitlines()]
    changed = [name for expected, name in pins
               if hashlib.sha256(fixture_path(name).read_bytes()).hexdigest() != expected]
    return Verdict(cases=len(pins), failing=tuple(changed))
