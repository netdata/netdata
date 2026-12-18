# SPDX-License-Identifier: GPL-3.0-or-later
"""Capture the unchanged pinned Prometheus limit helper using the existing Go toolchain (refresh.py api-limits)."""

import base64
import hashlib
import json
import os
from pathlib import Path
import shlex
import subprocess
import tempfile

from build import directory, tool_path

HERE = Path(__file__).resolve().parent
# The stored capture the protocol_api_limits group replays.
STORED = HERE / "api-limit-original.json"
COMMIT = "5241a27fe3c6983549fccc32f6e65917408c63cd"
SOURCE_SHA256 = "5bd89a463770edd6f12bc3691e01e36a06f9362be67afa45ec2b1af3e9602756"


def digest(data):
    return hashlib.sha256(data).hexdigest()


def capture(upstream, *, output):
    """The capture's bytes, from the pinned Prometheus sources; its work goes to a new directory below `output`."""
    source = (directory(upstream) / "web/api/v1/api.go").read_bytes()
    if digest(source) != SOURCE_SHA256:
        raise ValueError("api.go differs from the pinned Prometheus source")
    begin = source.index(b"func parseLimitParam(")
    position = source.index(b"{", begin)
    depth = 1
    end = position + 1
    while depth:
        if source[end] == ord("{"):
            depth += 1
        elif source[end] == ord("}"):
            depth -= 1
        end += 1
    original = source[begin:end]
    task = Path(tempfile.mkdtemp(prefix="api-limit-original-", dir=output))
    inputs = [
        b"", b"0", b"-0", b"+0", b"1", b"+0007", b"-1", b"-0001", b"2147483648",
        b"9223372036854775807", b"9223372036854775808", b"-9223372036854775808", b"-9223372036854775809",
        b"18446744073709551615", b"18446744073709551616", b"9223372036854775808x", b"184467440737095516160x",
        b"0000000000000000000000000000000007", b"+", b"-", b"++1", b"--1", b" 1", b"1 ", b"1.0", b"1e3",
        b"0x10", b"1_0", b"\x00", b"\xff", b"a\n\"\\", "١".encode(), "日本".encode(), b"0" * 8192 + b"1",
    ]
    cases = [
        {"id": f"limit-{index:03d}", "input": base64.b64encode(value).decode()} for index, value in enumerate(inputs)
    ]
    (task / "inputs.json").write_text(json.dumps(cases) + "\n")
    program = (
        '''// SPDX-License-Identifier: Apache-2.0
package main
import ("encoding/base64"; "encoding/json"; "errors"; "fmt"; "os"; "runtime"; "strconv")
'''
        + original.decode()
        + (
            '\n'
            'type Input struct { ID string `json:"id"`; Input string `json:"input"` }\n'
            'func main() {\n'
            ' if runtime.Version() != "go1.27.1" || runtime.GOARCH != "amd64" { panic("capture requires pinned Go1.'
            '27.1 AMD64") }\n'
            ' var inputs []Input\n'
            ' if err := json.NewDecoder(os.Stdin).Decode(&inputs); err != nil { panic(err) }\n'
            ' for _, input := range inputs {\n'
            '  raw, err := base64.StdEncoding.DecodeString(input.Input); if err != nil { panic(err) }\n'
            '  value, err := parseLimitParam(string(raw))\n'
            '  row := map[string]any{"id": input.ID, "op": "limit", "input": input.Input, "success": err == nil}\n'
            '  if err == nil { row["limit"] = strconv.FormatInt(int64(value), '
            '10) } else { row["error_message"] = base64.StdEncoding.EncodeToString([]byte(err.Error())) }\n'
            '  encoded, err := json.Marshal(row); if err != nil { panic(err) }; fmt.Println(string(encoded))\n'
            ' }\n'
            '}\n'
        )
    )
    (task / "main.go").write_text(program)
    environment = os.environ.copy()
    environment.update(GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off", GOWORK="off")
    command = [tool_path("go", environment), "run", str(task / "main.go")]
    print(shlex.join(command), flush=True)
    with (
        (task / "inputs.json").open("rb") as stdin,
        (task / "stdout").open("xb") as stdout,
        (task / "stderr").open("xb") as stderr,
    ):
        code = subprocess.run(command, cwd=task, env=environment, stdin=stdin, stdout=stdout, stderr=stderr,
                              timeout=1800, check=False).returncode
    if code:
        raise RuntimeError(f"original capture failed; see {task / 'stderr'}")
    rows = [json.loads(line) for line in (task / "stdout").read_text().splitlines()]
    if len(rows) != len(cases) or [row["id"] for row in rows] != [row["id"] for row in cases]:
        raise ValueError("original capture roster changed")
    result = {
        "schema_version": 1,
        "reference": {
            "repository": "prometheus/prometheus",
            "commit": COMMIT,
            "module": "github.com/prometheus/prometheus@v0.315.0",
            "go": "go1.27.1",
            "architecture": "amd64",
            "source": "web/api/v1/api.go",
            "source_sha256": digest(source),
            "helper_sha256": digest(original),
        },
        "helpers": rows,
        "selectors": [],
        "selector_labelsets": [],
    }
    return (json.dumps(result, indent=2, ensure_ascii=True) + "\n").encode()
