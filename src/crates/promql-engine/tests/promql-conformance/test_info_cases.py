"""The extreme-timestamp INFO cases must exercise the joins they declare."""
import unittest
from copy import deepcopy

from info_cases import checked_timestamp_outcomes


def empty_result(ident):
    return {"id": ident, "kind": "vector", "rows": [], "warnings": [], "infos": []}


class InfoTimestampTests(unittest.TestCase):
    def test_empty_extreme_cases_cannot_qualify_joins(self):
        for direction in ("positive", "negative"):
            for operation in ("newest", "duplicate"):
                group = {"id": f"timestamp-fixed-{direction}-{operation}",
                         "requests": [{"id": "extreme", "mode": "instant", "time_ms": 0}]}
                with self.subTest(direction=direction, operation=operation), self.assertRaises(ValueError):
                    checked_timestamp_outcomes([group], {"results": [empty_result("extreme")]})

    def test_wrong_winner_value_labels_or_timestamp_fail(self):
        group = {"id": "timestamp-fixed-positive-newest",
                 "requests": [{"id": "extreme", "mode": "instant", "time_ms": 0}]}
        row = empty_result("extreme")
        row["rows"] = [{"labels": [{"name": "ZGF0YQ==", "value": "bmV3"},
                                   {"name": "aW5zdGFuY2U=", "value": "YQ=="},
                                   {"name": "am9i", "value": "d29ya2Vy"}],
                        "points": [{"time_ms": 0, "kind": "float", "float": "3ff0000000000000"}]}]
        checked_timestamp_outcomes([group], {"results": [row]})
        for wrong in ("label", "value", "time", "error"):
            changed = deepcopy(row)
            if wrong == "label":
                changed["rows"][0]["labels"][0]["value"] = "b2xk"
            elif wrong == "value":
                changed["rows"][0]["points"][0]["float"] = "4024000000000000"
            elif wrong == "time":
                changed["rows"][0]["points"][0]["time_ms"] = 1
            else:
                changed["kind"] = "error"
            with self.subTest(wrong=wrong), self.assertRaises(ValueError):
                checked_timestamp_outcomes([group], {"results": [changed]})
