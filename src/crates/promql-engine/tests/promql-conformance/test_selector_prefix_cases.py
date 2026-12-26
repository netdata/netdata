"""The prefix cases keep the source bytes, and a changed source table is rejected."""
import base64
from copy import deepcopy
import re
import unittest

import selector_prefix_cases as prefix


class PrefixCoverageTests(unittest.TestCase):
    def test_complete_complements_preserve_source_bytes_and_unique_values(self):
        data = prefix.load_inputs()
        dataset, requests, expected = prefix.cases()
        self.assertEqual(len(dataset["series"]), 52)
        self.assertEqual(len(requests), 104)
        self.assertEqual(sum(bool(row["rows"]) for row in expected["results"]), 52)
        for index in range(0, 104, 2):
            first, second = expected["results"][index:index + 2]
            self.assertNotEqual(bool(first["rows"]), bool(second["rows"]))
            row = (first["rows"] or second["rows"])[0]
            self.assertEqual(int(row["points"][0]["float"], 16),
                             int(dataset["series"][index // 2]["points"][0]["float"], 16))
        self.assertEqual(len({row["points"][0]["float"] for row in dataset["series"]}), 52)
        self.assertEqual(sum(b"\n" in base64.b64decode(row["labels"][2]["value"])
                             for row in dataset["series"]), 2)
        for request in requests:
            pattern = re.search(r'subject(?:=~|!~)"((?:\\x[0-9a-f]{2})+)"}', request["query"])
            self.assertIsNotNone(pattern)
            decoded = bytes.fromhex(pattern.group(1).replace("\\x", ""))
            source = data["cases"][int(request["id"].split(":")[1])]
            self.assertEqual(decoded, base64.b64decode(source["pattern"]))

    def test_source_mutations_are_rejected(self):
        for mutation in ("remove", "duplicate", "reorder", "computed", "membership", "count", "newline"):
            with self.subTest(mutation=mutation):
                data = deepcopy(prefix.load_inputs())
                if mutation == "remove":
                    data["cases"].pop()
                elif mutation == "duplicate":
                    data["cases"][1] = deepcopy(data["cases"][0])
                elif mutation == "reorder":
                    data["cases"].reverse()
                elif mutation == "computed":
                    data["cases"][0]["pattern"] = {"expression": "pattern"}
                elif mutation == "membership":
                    data["cases"][0]["expectedMatches"][0], data["cases"][0]["expectedNotMatches"][0] = (
                        data["cases"][0]["expectedNotMatches"][0], data["cases"][0]["expectedMatches"][0])
                elif mutation == "count":
                    data["cases"][0]["expectedLiteralPrefixMatchers"] += 1
                else:
                    data["cases"][0]["expectedMatches"][-1] = base64.b64encode(b"xyz-016a-ixb-dp\\n").decode()
                with self.assertRaises(ValueError):
                    prefix.validate_extraction(data)

    def test_the_committed_ledger_passes(self):
        prefix.validate_extraction(prefix.load_inputs())
