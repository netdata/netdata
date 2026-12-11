"""Read conformance reference documents in their stored representation."""
import gzip
import json
from pathlib import Path


def load(path):
    path = Path(path)
    if path.suffix == ".gz":
        with gzip.open(path, "rt", encoding="utf-8") as source:
            return json.load(source)
    return json.loads(path.read_bytes())


def store(path, document):
    data = (json.dumps(document, indent=2) + "\n").encode()
    Path(path).write_bytes(gzip.compress(data, compresslevel=9, mtime=0))
