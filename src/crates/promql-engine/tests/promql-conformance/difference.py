# SPDX-License-Identifier: GPL-3.0-or-later
"""Say in words how a failing answer differs, without what depends on the data: numbers, names, positions.

Two cases with one cause have the same description, or nearly so. The recorded classes, the search with generated
queries and its shrinker use it to tell failures apart.
"""
import base64
from collections import Counter
import re

from query import result_base64


def described(reference, outcome, paths):
    """The parts in which the helper's answer `outcome` differs from Prometheus's answer `reference`, sorted.

    `paths` are the places that compare.difference names for the case (none for an answer "unsupported").
    """
    if "stopped" in outcome:
        # A panic says where in its first line and what in its second.
        return ["stopped: " + _numberless(" ".join(outcome["stopped"].splitlines()[:2]))]
    if "unsupported" in outcome:
        return ["refused: " + bytes.fromhex(outcome["unsupported"]).decode(errors="replace")]
    if any(path.startswith("malformed result") for path in paths):
        return list(paths)
    actual = result_base64(outcome["result"])
    if "kind" in paths:
        if reference["kind"] == "error":
            return ["an answer for the error: " + _message(reference)]
        if actual["kind"] == "error":
            return ["an error for the answer: " + _message(actual)]
        return ["type of the result"]
    parts = set()
    for path in paths:
        if path in ("warnings", "infos"):
            parts.update(_annotations(path, reference[path], actual[path], reference["kind"] == "error"))
        elif path == "error":
            parts.add(_errors(reference, actual))
        elif path == "series membership":
            parts.add("order of the rows" if _labels(reference) == _labels(actual) else "labels of the rows")
        elif path.endswith("start_time_ms"):
            parts.add("value: start_time_ms")
        elif path.endswith(("point count", "typed timestamps", "time_ms", ".kind")):
            parts.add("points")
        else:
            parts.add("value: " + re.sub(r"^row\[\d+\]\.point\[\d+\]\.|\[-?\d+\]", "", path))
    # Without a path the case fails for its bits alone (strict bits).
    return sorted(parts) or ["bits"]


def about_rows(part):
    """Whether a part describes the rows of the answer, not its kind, error, warnings or infos."""
    return part.startswith(("labels of the rows", "order of the rows", "points", "value: "))


def request_text(request, query):
    """What the expression "request" of a class is matched against: `server-default range sum(m)`."""
    return f"{request['profile']} {request['mode']} {query}"


def covers(entry, parts, request=None):
    """Whether a class of known_differences.json says that its cases differ in this way, in every part.

    `entry` states it with the regular expression "difference", for one part. With `request` (see request_text) its
    expression "request", where it has one, must match too. A failure without a description belongs to no class.
    """
    return ("difference" in entry and bool(parts) and all(re.search(entry["difference"], part) for part in parts)
            and (request is None or re.search(entry.get("request", ""), request) is not None))


def _text(value):
    return base64.b64decode(value).decode(errors="replace")


def _numberless(text):
    text = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+Z", "#", text)
    return re.sub(r"-?\b\d+(\.\d+)?(e[+-]?\d+)?\b", "#", text)


def _unplaced(text):
    """A message of PromQL without its position in the query."""
    return re.sub(r"\s*\(\d+:\d+\)$", "", text)


def _plain(text):
    """A message of PromQL without its position, names, labels and numbers."""
    return _numberless(re.sub(r'"(?:[^"\\]|\\.)*"|\{[^{}]*\}', "_", _unplaced(text)))


def _message(result):
    return _plain(_text(result["error"]["message"]))


def _errors(reference, actual):
    ours, theirs = _message(actual), _message(reference)
    if ours == theirs:
        return f"details of the error: {ours}"
    return f"another error: {ours} | Prometheus: {theirs}"


def _annotations(kind, reference, actual, failed):
    """The parts about warnings or infos; `failed` tells that both answers are errors, which some defects need."""
    ours, theirs = set(map(_text, actual)), set(map(_text, reference))
    extra, missing = Counter(map(_unplaced, ours - theirs)), Counter(map(_unplaced, theirs - ours))
    parts = {f"place of the {kind}: {_plain(text)}" for text in extra & missing}
    extra, missing = (Counter(map(_plain, left)) for left in (extra - missing, missing - extra))
    beside = " beside the error" if failed else ""
    return parts | {f"{what} {kind}{beside}: {text}" for what, texts in (
        ("details of the", extra & missing), ("extra", extra - missing), ("missing", missing - extra))
        for text in texts}


def _labels(result):
    return sorted(sorted((label["name"], label["value"]) for label in row["labels"]) for row in result["rows"])
