"""Falsify kernel input/provenance coverage and complete-result comparison."""
import copy
import unittest

from histogram import compare_kernels, compare_results, requests
from histogram_reference import COMMIT, input_ledger, validate_cases


class HistogramReferenceTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.ledger = input_ledger()
        # These are decoder fixtures; numerical correctness uses executed Go results.
        empty_float = next(case["declared"] for case in cls.ledger["cases"]
                           if case["id"] == "TestFloatHistogramCopy:000")
        cls.document = {"schema_version": 1, "commit": COMMIT, "go_version": "go1.27.1",
                        "go_os": "linux", "go_arch": "amd64", "original_assertions_passed": True, "cases": []}
        for binding in cls.ledger["cases"]:
            case = copy.deepcopy(binding)
            if case["mode"] == "float-equality-pair":
                case["actual"] = {"forward": False, "reverse": False,
                                  "left_after": copy.deepcopy(case["request"]["left"]),
                                  "right_after": copy.deepcopy(case["request"]["right"])}
                if case["declared"] is not None:
                    case["actual"].update(case["declared"])
            elif case["mode"] == "float-overflow":
                case["actual"] = {"overflow": False, "input_after": copy.deepcopy(case["request"]["input"])}
            elif case["mode"] == "float-arithmetic-set":
                results = []
                for index, operation in enumerate(case["request"]["operations"]):
                    expectation = (case["declared"]["operations"][index] if case["declared"] is not None else
                                   {"error": "", "flags": None, "final": copy.deepcopy(operation["left"])})
                    raw = {
                        "result": None if expectation["error"] else copy.deepcopy(operation["left"]),
                        "receiver_after": copy.deepcopy(operation["left"]),
                        "argument_after": copy.deepcopy(operation["right"]),
                        "compensation_after": copy.deepcopy(operation["compensation"]),
                        "error": expectation["error"],
                        "histogram_error": bool(expectation["error"]),
                        "counter_reset_collision": False,
                        "nhcb_bounds_reconciled": False,
                    }
                    if expectation["flags"] is not None:
                        raw.update(expectation["flags"])
                    fold = (
                        copy.deepcopy(raw) if operation["operation"] == "kahan" and raw["result"] is not None else None
                    )
                    final = (
                        copy.deepcopy(expectation["final"])
                        if operation["compact"] and raw["result"] is not None
                        else None
                    )
                    results.append({"raw": raw, "fold": fold, "final": final})
                case["actual"] = {"operations": results}
            elif case["mode"] == "float-kahan-compact":
                case["actual"] = {"input_after": copy.deepcopy(case["request"]["input"]),
                                  "compensation_after": copy.deepcopy(case["request"]["compensation"])}
                if case["declared"] is not None:
                    for key in ("positive_spans", "positive_buckets"):
                        case["actual"]["input_after"][key] = copy.deepcopy(case["declared"][key])
                    case["actual"]["compensation_after"]["positive_buckets"] = copy.deepcopy(
                        case["declared"]["compensation_positive_buckets"]
                    )
            elif case["declared"] is not None:
                case["actual"] = copy.deepcopy(case["declared"])
            elif case["mode"] in {"compensated-add", "compensated-sub"}:
                case["actual"] = {"sum": "0000000000000000", "compensation": "0000000000000000"}
            elif case["mode"] == "float-copy-to-schema":
                case["actual"] = {
                    "result": copy.deepcopy(empty_float),
                    "input_after": copy.deepcopy(case["request"]["input"]),
                }
            elif case["mode"] == "float-reduce-resolution":
                case["actual"] = {"result": copy.deepcopy(empty_float), "error": "", "histogram_error": False}
            elif case["mode"] == "exponential-bound":
                case["actual"] = "0000000000000000"
            elif case["mode"] == "exponential-bound-table":
                case["actual"] = [["3fe0000000000000"] * (1 << schema) for schema in range(9)]
            elif case["mode"] == "float-iterator-set":
                case["actual"] = {"buckets": {route: None for route in case["request"]["routes"]}, "panic": ""}
            elif case["mode"] == "float-zero-bucket":
                case["actual"] = {
                    "bucket": {
                        "lower": "0000000000000000",
                        "upper": "0000000000000000",
                        "count": "0000000000000000",
                        "index": 0,
                        "lower_inclusive": True,
                        "upper_inclusive": True,
                    },
                    "panic": "",
                }
            elif case["mode"] == "custom-bounds-match":
                case["actual"] = {"forward": False, "reverse": False}
            elif case["mode"] == "float-detect-reset":
                case["actual"] = {
                    "reset": False,
                    "current_after": copy.deepcopy(case["request"]["current"]),
                    "previous_after": copy.deepcopy(case["request"]["previous"]),
                }
            elif case["mode"] == "float-zero-threshold":
                case["actual"] = {
                    "result": {
                        "count": "0000000000000000",
                        "threshold": "0000000000000000",
                        "compensation": "0000000000000000",
                    },
                    "panic": "",
                    "input_after": copy.deepcopy(case["request"]["input"]),
                    "compensation_after": copy.deepcopy(case["request"]["compensation"]),
                }
            else:
                case["actual"] = copy.deepcopy(empty_float)
            if case["mode"] == "float-reduce-resolution" and case["actual"]["result"] is None:
                case["actual"]["result"] = copy.deepcopy(empty_float)
            cls.document["cases"].append(case)

    def test_complete_decoder_roster(self):
        self.assertEqual(validate_cases(self.document, self.ledger["tables"]),
                         {"original_table_cases": 238, "supplemental_cases": 5843, "total": 6081})

    def test_valid_but_rebound_inputs_are_rejected(self):
        mutations = [
            ("TestFloatHistogramMul:000", lambda case: case["request"].update(scalar="0000000000000000")),
            ("TestFloatHistogramCopy:000", lambda case: case["request"]["input"].update(positive_spans=[])),
            ("TestHistogramToFloat:001", lambda case: case["request"].update(destination=None)),
            ("supplement:arithmetic:float-mul:0:0:0", lambda case: case["request"]["input"].update(reset_hint=255)),
            ("supplement:arithmetic:float-mul:0:0:0", lambda case: case["request"].update(scalar="8000000000000000")),
            ("supplement:compensated-add:0:0", lambda case: case["request"].update(compensation="0000000000000000")),
            ("TestFloatHistogramCompact:000", lambda case: case["request"].update(max_empty=1)),
            ("TestFloatHistogramCopyToSchema:001", lambda case: case["request"].update(target_schema=-1)),
            (
                "TestFloatHistogramReduceResolution:negative offset",
                lambda case: case["request"]["input"]["positive_spans"][1].update(Offset=0),
            ),
            ("TestGetBoundExponential:000", lambda case: case["request"].update(index=0)),
            ("supplement:bound:8:255:-1075", lambda case: case["request"].update(schema=7)),
            ("TestFloatBucketIteratorTargetSchema:regular", lambda case: case["request"].update(target_schema=0)),
            ("TestFloatCustomBucketsIterators:000", lambda case: case["request"].update(routes=["positive"])),
            ("supplement:iterator:1:3", lambda case: case["request"].update(start="0000000000000000")),
            ("TestFloatHistogramDetectReset:000", lambda case: case["request"]["current"].update(reset_hint=1)),
            ("TestCustomBucketBoundsMatch:000", lambda case: case["request"].update(left=[])),
            (
                "supplement:zero-threshold:15",
                lambda case: case["request"]["compensation"].update(zero_count="0000000000000000"),
            ),
            ("TestFloatHistogramAdd:000", lambda case: case["request"]["operations"][0].update(operation="sub")),
            (
                "TestKahanAddWithCompHistogram:000",
                lambda case: case["request"]["operations"][0].update(compensation=None),
            ),
            ("TestFloatHistogramKahanCompactSpanMerge:000", lambda case: case["request"].update(max_empty=0)),
            ("TestFloatHistogramEquals:000", lambda case: case["request"]["left"].update(count="0000000000000000")),
            ("supplement:equality:28", lambda case: case["request"]["left"]["positive_spans"][0].update(Offset=0)),
            ("supplement:overflow:5:3", lambda case: case["request"]["input"].update(custom_values=None)),
        ]
        for identity, mutate in mutations:
            with self.subTest(identity=identity):
                document = copy.deepcopy(self.document)
                mutate(next(case for case in document["cases"] if case["id"] == identity))
                with self.assertRaises(ValueError):
                    validate_cases(document, self.ledger["tables"])

    def test_same_mode_payload_cannot_replace_another_case(self):
        document = copy.deepcopy(self.document)
        for key in ("request", "actual", "declared"):
            document["cases"][0][key] = copy.deepcopy(document["cases"][1][key])
        with self.assertRaises(ValueError):
            validate_cases(document, self.ledger["tables"])

    def test_declarations_and_source_positions_are_bound(self):
        for mutation in ("prefix", "line", "case_line", "source_sha256", "variable"):
            with self.subTest(mutation=mutation):
                tables = copy.deepcopy(self.ledger["tables"])
                if mutation == "prefix":
                    tables[0]["prefix"] += "\n// replaced declaration\n"
                elif mutation == "line":
                    tables[0]["line"] += 1
                elif mutation == "case_line":
                    tables[0]["case_lines"][0] = tables[0]["case_lines"][1]
                elif mutation == "source_sha256":
                    tables[0]["source_sha256"] = "0" * 64
                else:
                    tables[-1]["variable"] = "cases"
                with self.assertRaises(ValueError):
                    validate_cases(self.document, tables)

    def test_missing_duplicate_and_extra_cases_are_rejected(self):
        for mutation in ("missing", "duplicate", "extra"):
            with self.subTest(mutation=mutation):
                document = copy.deepcopy(self.document)
                if mutation == "missing":
                    document["cases"].pop()
                elif mutation == "duplicate":
                    document["cases"][-1] = copy.deepcopy(document["cases"][0])
                else:
                    document["cases"].append(copy.deepcopy(document["cases"][0]))
                with self.assertRaises(ValueError):
                    validate_cases(document, self.ledger["tables"])

    def test_numeric_bit_differences_are_reported_and_discrete_fields_remain_exact(self):
        expected = {"zero": {"sum": "0000000000000000"}, "nan": {"sum": "7ff8000000000001"}}
        output = [{"id": "zero", "actual": {"sum": "8000000000000000"}},
                  {"id": "nan", "actual": {"sum": "fff8000000000001"}}]
        report = compare_results(expected, output)
        self.assertTrue(report["semantic_pass"])
        self.assertFalse(report["bitwise_pass"])
        self.assertEqual(len(report["bit_differences"]), 2)
        for actual in ({"schema": 1}, {"schema": False}, {"schema": 0, "extra": 0}):
            with self.subTest(actual=actual):
                self.assertFalse(compare_results({"case": {"schema": 0}},
                                                 [{"id": "case", "actual": actual}])["semantic_pass"])

    def test_bound_underflow_is_compared_exactly(self):
        for expected_bits, actual_bits in (("0000000000000001", "0000000000000000"),
                                           ("0000000000000000", "8000000000000000")):
            with self.subTest(expected=expected_bits):
                expected = {"bound": expected_bits}
                output = [{"id": "bound", "actual": actual_bits}]
                self.assertTrue(compare_results(expected, output)["semantic_pass"])
                self.assertFalse(compare_results(expected, output, {"bound"})["semantic_pass"])

    def test_complete_candidate_output_is_required(self):
        expected = {"case": {"positive_spans": None}}
        for output in ([], [{"id": "unknown", "actual": {"positive_spans": None}}],
                       [{"id": "case", "actual": {"positive_spans": None}}] * 2):
            with self.subTest(output=output), self.assertRaises(ValueError):
                compare_results(expected, output)
        report = compare_results(expected, [{"id": "case", "actual": {"positive_spans": []}}])
        self.assertFalse(report["semantic_pass"])

    def test_read_only_operand_bit_changes_fail_even_when_booleans_are_unchanged(self):
        for identity, field in (("TestFloatHistogramEquals:000", "left_after"),
                                ("supplement:overflow:1:1", "input_after")):
            with self.subTest(identity=identity):
                case = next(case for case in self.document["cases"] if case["id"] == identity)
                inputs, expected = requests({"cases": [case]})
                output = [{"id": key, "actual": copy.deepcopy(value)} for key, value in expected.items()]
                self.assertTrue(compare_kernels(inputs, expected, output)["semantic_pass"])
                original = output[0]["actual"][field]["count"]
                output[0]["actual"][field]["count"] = f"{int(original, 16) + 1:016x}"
                self.assertFalse(compare_kernels(inputs, expected, output)["semantic_pass"])
                document = copy.deepcopy(self.document)
                captured = next(case for case in document["cases"] if case["id"] == identity)
                captured["actual"][field]["count"] = output[0]["actual"][field]["count"]
                with self.assertRaises(ValueError):
                    validate_cases(document, self.ledger["tables"])


if __name__ == "__main__":
    unittest.main()
