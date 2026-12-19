"""refresh.py's safety rules, on scratch files only: it never touches a stored file unless asked, and then whole."""
import gzip
import json
import os
import sys

import pytest

import layout
import refresh


def test_output_inside_the_sources_or_the_test_data_is_refused(tmp_path):
    data = tmp_path / "testdata"
    roots = refresh.forbidden(data)
    for directory in (layout.ROOT, layout.CRATE / "src", layout.CRATE / "src/frontend", data, data / "out"):
        with pytest.raises(ValueError, match="is inside"):
            refresh.output_targets(directory, ["x.json"], [], roots)


def test_output_onto_a_stored_file_is_refused(tmp_path):
    stored = tmp_path / "stored"
    stored.mkdir()
    (stored / "table.rs").write_bytes(b"stored\n")
    link = tmp_path / "link"
    link.symlink_to(stored)
    for directory in (stored, link):
        with pytest.raises(ValueError, match="is a stored file"):
            refresh.output_targets(directory, ["table.rs"], [stored / "table.rs"], ())
    assert (stored / "table.rs").read_bytes() == b"stored\n"


def test_output_never_overwrites(tmp_path):
    (tmp_path / "made.json").write_bytes(b"earlier result\n")
    with pytest.raises(ValueError, match="exists"):
        refresh.output_targets(tmp_path, ["made.json"], [], ())
    assert refresh.output_targets(tmp_path / "new", ["a", "b"], [], ()) == [tmp_path / "new/a", tmp_path / "new/b"]


def test_a_failed_write_changes_no_stored_file(tmp_path):
    first, second = tmp_path / "first.rs", tmp_path / "second.rs"
    first.write_bytes(b"first\n")
    second.write_bytes(b"second\n")
    calls = []

    def fails_on_the_second(path, content):
        calls.append(path)
        if len(calls) == 2:
            raise OSError("disk full")
        return refresh._temporary(path, content)

    with pytest.raises(OSError, match="disk full"):
        refresh.replace_files({first: b"new first\n", second: b"new second\n"}, temporary=fails_on_the_second)
    assert (first.read_bytes(), second.read_bytes()) == (b"first\n", b"second\n")
    assert sorted(path.name for path in tmp_path.iterdir()) == ["first.rs", "second.rs"]


def test_a_write_replaces_every_file_and_keeps_its_mode(tmp_path):
    first, second = tmp_path / "first.rs", tmp_path / "second.rs"
    first.write_bytes(b"first\n")
    first.chmod(0o640)
    refresh.replace_files({first: b"new first\n", second: b"new second\n"})
    assert (first.read_bytes(), second.read_bytes()) == (b"new first\n", b"new second\n")
    assert (first.stat().st_mode & 0o777, second.stat().st_mode & 0o777) == (0o640, 0o644)
    assert sorted(path.name for path in tmp_path.iterdir()) == ["first.rs", "second.rs"]


def test_a_missing_stored_file_is_reported(tmp_path):
    verdict, equal, _ = refresh.compared(refresh.BY_NAME["literal-cases"], tmp_path / "missing.json", b"{}\n")
    assert (verdict, equal) == ("no stored file to compare with", False)


def test_the_statistics_ledger_is_equal_in_any_case_order(tmp_path):
    cases = [{"id": "a", "input": 1}, {"id": "b", "input": 2}]
    stored = gzip.compress(json.dumps({"source": "x", "cases": cases}).encode())
    stored_path = tmp_path / "ledger.json.gz"
    stored_path.write_bytes(stored)
    mode = refresh.BY_NAME["histogram-statistics-ledger"]
    reordered = gzip.compress(json.dumps({"source": "x", "cases": cases[::-1]}).encode())
    verdict, equal, lines = refresh.compared(mode, stored_path, reordered)
    assert equal and verdict.startswith("equal by its rule") and "only reorder" in lines[-1]
    changed = gzip.compress(json.dumps({"source": "x", "cases": [cases[0]]}).encode())
    assert refresh.compared(mode, stored_path, changed)[:2] == ("different", False)


def test_every_rule_looser_than_bytes_is_named():
    for mode in refresh.REFRESHES:
        assert (mode.compare is None) == (mode.rule == "bytes"), mode.name
        assert mode.files and len(set(mode.files)) == len(mode.files), mode.name


def test_it_does_not_run_from_a_test(monkeypatch):
    monkeypatch.setattr(refresh, "inputs", lambda: pytest.fail("refresh.py looked for its inputs"))
    monkeypatch.setattr(sys, "argv", ["refresh.py", "literal-cases", os.devnull])
    with pytest.raises(SystemExit):
        refresh.main()
