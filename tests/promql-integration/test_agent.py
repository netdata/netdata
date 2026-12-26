# SPDX-License-Identifier: GPL-3.0-or-later
"""The Agent's own test entries, started from the Agent binary that --promql-agent names.

test_storage runs the storage fixture (-W promql-dbengine-storage) one phase and codec at a time. The phases of a
codec run in their order and each runs once: a test that selects a later phase alone runs the earlier ones first.
When a phase fails, the later phases of its codec that need it fail too, with a message that names it.
test_live starts the HTTP fixture (-W promql-http-fixture) once per codec and sends it real HTTP requests.
"""
import pytest

from conftest import together
import live
import storage

PROMQL_NEEDS = ("agent",)
# The storage phases of each codec in this process, by codec.
STORAGE = {}


def pytest_generate_tests(metafunc):
    codecs = metafunc.config.promql_codecs
    if metafunc.function.__name__ == "test_storage":
        metafunc.parametrize(("codec", "phase"), [
            pytest.param(codec, phase, id=f"{codec}-{phase}", marks=together(f"storage-{codec}"))
            for codec in codecs for phase in storage.PHASES])
    elif "codec" in metafunc.fixturenames:
        metafunc.parametrize("codec", codecs)


def test_storage(toolbox, request, codec, phase):
    binary = toolbox.find("agent")["binary"]
    if codec not in STORAGE:
        directory = toolbox.scratch(f"storage-{codec}")
        STORAGE[codec] = toolbox.check(request.node, lambda: storage.Storage(binary, directory, codec),
                                       evidence=directory)
    phases = STORAGE[codec]
    toolbox.check(request.node, lambda: phases.run(phase), evidence=phases.directory)


def test_live(toolbox, request, codec):
    binary = toolbox.find("agent")["binary"]
    directory, runtime = toolbox.scratch("live"), toolbox.agent_runtime()
    toolbox.check(request.node, lambda: live.check(binary, codec, directory, runtime), evidence=directory)
