# SPDX-License-Identifier: GPL-3.0-or-later
"""Production C files compiled with shims and a probe, one test per probe; no Agent starts.

CC selects the compiler; --promql-emulator runs the probes of a cross compiler.
"""
import backing
import checkpoints
import journal_lookup
import journal_pages

PROMQL_NEEDS = ("cc",)


def run(toolbox, request, module, name):
    directory = toolbox.scratch(name)
    compiler = toolbox.find("cc")["command"]
    toolbox.check(request.node, lambda: module.check(directory, compiler, toolbox.emulator()), evidence=directory)


def test_backing(toolbox, request):
    """The backing I/O of src/web/api/promql/backing.c, with sparse offsets above 2 GiB."""
    run(toolbox, request, backing, "backing")


def test_checkpoints(toolbox, request):
    """The checkpoint and backing owners, with controlled allocation and I/O failures."""
    run(toolbox, request, checkpoints, "checkpoints")


def test_journal_lookup(toolbox, request):
    """The journal metric lookup of src/database/engine/demand.c (JOURNAL_METRIC_LOOKUP.md)."""
    run(toolbox, request, journal_lookup, "journal-lookup")


def test_journal_pages(toolbox, request):
    """The journal page search of src/database/engine/demand.c (JOURNAL_PAGE_SEARCH.md)."""
    run(toolbox, request, journal_pages, "journal-pages")
