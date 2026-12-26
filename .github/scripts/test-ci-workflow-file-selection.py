#!/usr/bin/env python3

import fnmatch
import json
import os
import re
import shlex
import shutil
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path, PurePosixPath


ROOT = Path(__file__).resolve().parents[2]
REVIEW_WORKFLOW = ROOT / ".github/workflows/review.yml"
GO_TESTS_WORKFLOW = ROOT / ".github/workflows/go-tests.yml"
CODEQL_WORKFLOW = ROOT / ".github/workflows/codeql.yml"
SOW_WORKFLOW = ROOT / ".github/workflows/sow.yml"
BUILD_WORKFLOW_STEPS = (
    (ROOT / ".github/workflows/build.yml", "Check build files"),
    (ROOT / ".github/workflows/docker.yml", "Check build system files"),
)

SHELL_PATH_RE = re.compile(r"\.sh(?:\.in)?$")
SHELL_FIND_PATTERNS = ("*.sh", "*.sh.in")
BROAD_GO_PATH_PATTERNS = (
    "*.go",
    "go.mod",
    "go.sum",
    "**/*.go",
    "**/go.mod",
    "**/go.sum",
)


def isolated_git_env() -> dict[str, str]:
    # A hook can export the caller's repository or index even when cwd points at a fixture.
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
    return env


def shell_trigger_matches(path: str) -> bool:
    return SHELL_PATH_RE.search(path) is not None


def shell_scanner_matches(path: str) -> bool:
    name = PurePosixPath(path).name
    return any(fnmatch.fnmatchcase(name, pattern) for pattern in SHELL_FIND_PATTERNS)


def workflow_step(workflow: str, name: str) -> list[str]:
    lines = workflow.splitlines()
    marker = f"- name: {name}"
    starts = [index for index, line in enumerate(lines) if line.strip() == marker]

    if len(starts) != 1:
        raise ValueError(f"expected one {name!r} step, found {len(starts)}")

    start = starts[0]
    end = next(
        (
            index
            for index in range(start + 1, len(lines))
            if lines[index].strip().startswith("- name: ")
        ),
        len(lines),
    )
    return lines[start:end]


def literal_block(step: list[str], key: str) -> set[str]:
    marker = f"{key}: |"
    starts = [index for index, line in enumerate(step) if line.strip() == marker]

    if len(starts) != 1:
        raise ValueError(f"expected one {key!r} block, found {len(starts)}")

    start = starts[0]
    indentation = len(step[start]) - len(step[start].lstrip())
    values = []
    for line in step[start + 1:]:
        if line.strip() and len(line) - len(line.lstrip()) <= indentation:
            break
        if line.strip():
            values.append(line.strip())

    return set(values)


class WorkflowFileSelectionTest(unittest.TestCase):
    def test_agent_builds_skip_private_ebpf_sources(self) -> None:
        selectors = {
            "build.yml": "Check source files",
            "checks.yml": "Check source files",
            "docker.yml": "Check source files",
            "packaging.yml": "Check files",
        }
        for filename, name in selectors.items():
            with self.subTest(workflow=filename):
                workflow = (ROOT / ".github/workflows" / filename).read_text()
                step = workflow_step(workflow, name)
                self.assertIn("src/go/plugin/ebpf/**/*.{c,cc,h,hh}", literal_block(step, "files_ignore"))
                self.assertTrue({"**/*.c", "**/*.cc", "**/*.h", "**/*.hh"} <= literal_block(step, "files"))
                self.assertIn("output_renamed_files_as_deleted_and_added: true", "\n".join(step))

        checks = (ROOT / ".github/workflows/checks.yml").read_text()
        step = workflow_step(checks, "Check development eBPF plugin files")
        self.assertTrue({"src/go/plugin/ebpf/**", "src/go/cmd/ebpfplugin/**",
                         "packaging/cmake/Modules/FindGo.cmake",
                         "packaging/cmake/Modules/NetdataDependencies.cmake",
                         "packaging/cmake/build-ebpf-dev.cmake.in"} <= literal_block(step, "files"))
        self.assertIn("**/*.md", literal_block(step, "files_ignore"))

    @unittest.skipUnless(shutil.which('node'), 'requires Node.js')
    def test_prometheus_selection_uses_changed_and_previous_paths(self) -> None:
        workflow = (ROOT / '.github/workflows/prometheus-profile-tests.yml').read_text(encoding='utf-8')
        step = workflow_step(workflow, 'Check modified files')
        start = next(index for index, line in enumerate(step) if line.strip() == 'script: |')
        script = textwrap.dedent('\n'.join(step[start + 1:]))
        runner = '''
const input = JSON.parse(require('fs').readFileSync(0, 'utf8'));
const context = {eventName: 'pull_request', repo: {}, issue: {number: 1},
  payload: {pull_request: {changed_files: input.count}}};
const github = {rest: {pulls: {listFiles: {}}}, paginate: async () => input.files};
const AsyncFunction = Object.getPrototypeOf(async function() {}).constructor;
new AsyncFunction('github', 'context', input.script)(github, context).then(console.log);
'''
        for files, count, expected in (
                ([{'filename': 'src/go/plugin/dem/synthetic/runtimehost/open.go'}], 1, 'false'),
                ([{'filename': 'src/go/plugin/dem/README.md'}], 1, 'false'),
                ([{'filename': 'src/go/internal/pgptest/key.go'}], 1, 'false'),
                ([{'filename': 'src/go/plugin/go.d/collector/prometheus/metadata.yaml'}], 1, 'true'),
                ([{'filename': 'src/go/plugin/go.d/collector/prometheus/profile-proofs/app/OPERATOR-MODEL.md'}],
                 1, 'true'),
                ([{'filename': 'src/go/plugin/go.d/collector/prometheus/collect.go'}], 1, 'true'),
                ([{'filename': 'src/go/go.mod'}], 1, 'true'),
                ([{'filename': 'src/go/pkg/web/client.go'}], 1, 'true'),
                ([{'filename': 'src/go/plugin/dem/config.go'},
                  {'filename': 'src/go/pkg/web/client.go'}], 2, 'true'),
                ([{'filename': 'src/go/plugin/dem/moved.go',
                   'previous_filename': 'src/go/plugin/go.d/collector/prometheus/moved.go'}], 1, 'true'),
                ([{'filename': 'src/go/plugin/dem/config.go'}], 2, 'true'),
                ([{'filename': '.github/workflows/prometheus-profile-tests.yml'}], 1, 'true')):
            with self.subTest(files=files, count=count):
                result = subprocess.run(['node', '-e', runner], text=True, capture_output=True,
                                        input=json.dumps({'script': script, 'files': files, 'count': count}))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_package_scope_for_rust_changes(self) -> None:
        from runpy import run_path

        select = run_path(str(ROOT / ".github/scripts/pr-package-scope.py"))["package_scope"]
        tool = "src/crates/otel-streams/src/bin/github.rs"
        ingestor = "src/crates/otel-ingestor/src/http_service.rs"
        netflow = "src/crates/netflow-plugin/src/main.rs"
        for paths, expected in (
            ([tool], "skip"),
            ([tool, "README.md"], "skip"),
            ([ingestor, "src/crates/wal/src/lib.rs"], "representative"),
            ([ingestor, "docs/opentelemetry/README.md"], "representative"),
            ([netflow, "README.md"], "representative"),
            ([tool, ingestor], "ordinary"),
            ([netflow, ingestor], "ordinary"),
            ([ingestor, "packaging/build-package.sh"], "ordinary"),
            ([tool, "src/crates/otel-streams/Cargo.toml"], "ordinary"),
            ([ingestor, "src/crates/Cargo.lock"], "ordinary"),
            (["src/crates/netdata-plugin/protocol/src/lib.rs"], "ordinary"),
            (["src/crates/otel-new/src/lib.rs"], "ordinary"),
            (["README.md"], "ordinary"),
            ([], "ordinary"),
        ):
            with self.subTest(paths=paths):
                self.assertEqual(select(("M", path) for path in paths), expected)

    def test_package_scope_for_removed_packaging_readme(self) -> None:
        tool = Path("src/crates/otel-streams/src/ws.rs")
        selector = ROOT / ".github/scripts/pr-package-scope.py"
        with tempfile.TemporaryDirectory() as temp:
            repo = Path(temp)
            git_env = isolated_git_env()
            def git(*args):
                return subprocess.check_output(
                    ["git", "-c", "user.name=CI", "-c", "user.email=ci@example.invalid",
                     *args], cwd=repo, env=git_env, text=True,
                ).strip()
            git("init", "-q")
            (repo / tool).parent.mkdir(parents=True)
            (repo / tool).write_text("// initial\n")
            (repo / "README.md").write_text("initial\n")
            git("add", "--", str(tool), "README.md")
            git("commit", "-qm", "base")
            base = git("rev-parse", "HEAD")
            (repo / tool).write_text("// changed\n")
            (repo / "README.md").unlink()
            git("add", "--", str(tool), "README.md")
            git("commit", "-qm", "remove package resource")
            def selected():
                return subprocess.check_output(
                    ["python3", str(selector), base, "HEAD"], text=True, cwd=repo, env=git_env,
                ).strip()
            self.assertEqual(selected(), "ordinary")
            (repo / "README.md").symlink_to("missing-resource")
            git("add", "--", "README.md")
            git("commit", "-qm", "change package resource type")
            self.assertEqual(selected(), "ordinary")

    def test_codeql_go_and_rust_source_selection(self) -> None:
        workflow = CODEQL_WORKFLOW.read_text(encoding="utf-8")
        cases = {
            "Go": (
                ("src/go/main.go", "src/go/plugin/ipmi/collector/ipmi/config.go",
                 "src/go/go.mod", "src/go/go.sum"),
                ("src/go/README.md", "src/go/plugin/example.go.md", "docs/src/go/main.go", "src/crates/main.rs"),
            ),
            "Rust": (
                ("src/crates/main.rs", "src/crates/netflow-plugin/src/main.rs",
                 "src/crates/Cargo.toml", "src/crates/Cargo.lock", "src/crates/netflow-plugin/Cargo.toml"),
                ("src/crates/README.md", "src/crates/main.rs.md", "docs/src/crates/main.rs", "src/go/main.go"),
            ),
        }
        for language, (accepted, rejected) in cases.items():
            step = "\n".join(workflow_step(workflow, f"Check for {language} changes"))
            match = re.search(r"grep -Eq '([^']+)'", step)
            self.assertIsNotNone(match)
            for paths, expected in ((accepted, 0), (rejected, 1)):
                for path in paths:
                    with self.subTest(language=language, path=path):
                        result = subprocess.run(["grep", "-Eq", match.group(1)], input=path + "\n",
                                                text=True, capture_output=True)
                        self.assertEqual(result.returncode, expected, result.stderr)

    def test_codeql_cpp_uses_cumulative_native_inputs(self) -> None:
        workflow = CODEQL_WORKFLOW.read_text()
        lines = workflow_step(workflow, "Check for C/C++ changes")
        start = next(i for i, line in enumerate(lines) if line.strip() == "run: |")
        script = textwrap.dedent("\n".join(lines[start + 1:]))

        with tempfile.TemporaryDirectory() as temp:
            repo = Path(temp)
            git_env = isolated_git_env()

            def git(*args):
                return subprocess.check_output(
                    ["git", "-c", "user.name=CI", "-c", "user.email=ci@example.invalid",
                     *args], cwd=repo, env=git_env, text=True,
                ).strip()

            def selected(base, head, always="false"):
                output = repo / ".git" / "outputs"
                output.write_text("")
                env = dict(git_env, BASE_SHA=base, HEAD_SHA=head, ALWAYS=always,
                           GITHUB_OUTPUT=str(output))
                subprocess.run(["bash", "-eo", "pipefail", "-c", script], cwd=repo,
                               env=env, check=True, capture_output=True)
                return output.read_text().strip()

            git("init", "-q")
            git("commit", "--allow-empty", "-qm", "base")
            base = git("rev-parse", "HEAD")
            alert = repo / "ram.conf"
            alert.write_text("alert fixture\n")
            (repo / "example.c.md").write_text("documentation\n")
            git("add", "--", "ram.conf", "example.c.md")
            git("commit", "-qm", "alerts and docs")
            docs = git("rev-parse", "HEAD")
            self.assertEqual(selected(base, docs), "run=false")
            self.assertEqual(selected(base, docs, always="true"), "run=true")
            private = repo / "src/go/plugin/ebpf/bpf/dcstat.bpf.c"
            private.parent.mkdir(parents=True)
            for name in (private.name, "probe.h", "reader.cc", "layout.hh", "native.CPP", "upper.C", "reader.inl"):
                with self.subTest(private_source=name):
                    source = private.with_name(name)
                    source.write_text(f"probe {name}\n")
                    git("add", "--", str(source.relative_to(repo)))
                    git("commit", "-qm", f"private {name} source")
                    self.assertEqual(selected(docs, "HEAD"), "run=false")
            self.assertEqual(selected(docs, "HEAD", always="true"), "run=true")
            shared = "src/collectors/ebpf.plugin/ebpfgo.plugin/apps_ebpf_shared_pid_row.h"
            (repo / shared).parent.mkdir(parents=True)
            git("mv", str(private.relative_to(repo)), shared)
            git("commit", "-qm", "move across plugin boundary")
            self.assertEqual(selected("HEAD^", "HEAD"), "run=true")
            self.assertEqual(selected(docs, "HEAD"), "run=true")
            git("mv", shared, str(private.relative_to(repo)))
            git("commit", "-qm", "move into private plugin")
            self.assertEqual(selected("HEAD^", "HEAD"), "run=true")
            for missing_base, missing_head in (("", docs), (base, ""), ("", ""), ("missing-base", docs)):
                with self.subTest(base=missing_base, head=missing_head):
                    self.assertEqual(selected(missing_base, missing_head), "run=true")
            # Each input should independently activate the query suite.
            for path in ("src/libnetdata/aral/aral.c", "src/a.cc", "src/a.h", "src/a.cpp", "src/a.hxx", "src/a.c++",
                         "src/deep/CMakeLists.txt", "src/go/plugin/ebpf/CMakeLists.txt",
                         "packaging/cmake/config.cmake.h.in", ".github/codeql/c-cpp-config.yml",
                         "src/exporting/prometheus/remote_write/remote_write.proto"):
                with self.subTest(path=path):
                    before = git("rev-parse", "HEAD")
                    f = repo / path
                    f.parent.mkdir(exist_ok=True, parents=True)
                    f.write_text("input\n")
                    git("add", "--", path)
                    git("commit", "-qm", "add input")
                    self.assertEqual(selected(before, "HEAD"), "run=true")
            (repo / "README.md").write_text("follow-up\n")
            git("add", "--", "README.md")
            git("commit", "-qm", "docs follow-up")
            self.assertEqual(selected(base, "HEAD"), "run=true")
            git("mv", "src/a.cc", "src/moved.md")
            git("commit", "-qm", "move source")
            self.assertEqual(selected("HEAD^", "HEAD"), "run=true")

    def test_instruction_and_public_skill_changes_trigger_sow_workflow(self) -> None:
        workflow = SOW_WORKFLOW.read_text(encoding="utf-8")
        paths_block = workflow.split("    paths:\n", 1)[1].split("\n\n", 1)[0]
        patterns = [line.strip()[2:].strip('"\'') for line in paths_block.splitlines()]
        # Require recursive directory coverage; a single '*' does not cross '/' in GitHub path filters.
        recursive_prefixes = [pattern[:-2] for pattern in patterns if pattern.endswith("/**")]

        for path in (
            ".agents/instructions/planning.md",
            "docs/netdata-ai/skills/query-netdata-agents/SKILL.md",
            "docs/netdata-ai/skills/query-netdata-cloud/how-tos/INDEX.md",
            "docs/netdata-ai/skills/query-snmp-traps/scripts/helper.sh",
        ):
            with self.subTest(path=path):
                self.assertTrue(any(path.startswith(prefix) for prefix in recursive_prefixes))

    def test_sow_scanner_selects_instructions_and_canonical_public_skills(self) -> None:
        workflow = SOW_WORKFLOW.read_text(encoding="utf-8")
        step = "\n".join(workflow_step(workflow, "Scan changed durable artifacts for sensitive data"))
        selection = re.search(r'git diff --name-only --diff-filter=ACMR "\$base\.\.\.\$head" -- (.*?)\|',
                              step, re.DOTALL)
        self.assertIsNotNone(selection)
        pathspecs = shlex.split(selection.group(1).replace("\\\n", " "))
        expected = {
            "AGENTS.md",
            ".agents/instructions/planning.md",
            ".agents/skills/repo-pr-reviews/SKILL.md",
            ".agents/sow/SOW.template.md",
            "docs/netdata-ai/skills/query-netdata-agents/SKILL.md",
            "docs/netdata-ai/skills/query-netdata-cloud/how-tos/INDEX.md",
            "docs/netdata-ai/skills/query-snmp-traps/scripts/helper.sh",
        }
        unrelated = {"docs/operator-guide.md", "src/example.c"}

        with tempfile.TemporaryDirectory(prefix="sow-file-selection-") as directory:
            root = Path(directory)
            subprocess.run(["git", "init", "--quiet", directory], check=True, capture_output=True)
            for path in expected | unrelated:
                file = root / path
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_text("Benign routing fixture.\n", encoding="utf-8")
            subprocess.run(["git", "add", "--", *sorted(expected | unrelated)], cwd=root, check=True)
            selected = subprocess.check_output(
                ["git", "diff", "--cached", "--name-only", "--diff-filter=ACMR", "--", *pathspecs],
                cwd=root, text=True,
            )
            self.assertEqual(set(selected.splitlines()), expected)

    def test_literal_block_ignores_indentation_and_blank_lines(self) -> None:
        workflow = """
  - name: Example
    with:
      files: |
        *.go

        go.mod
  - name: Next step
    run: true
"""

        step = workflow_step(workflow, "Example")
        self.assertEqual(literal_block(step, "files"), {"*.go", "go.mod"})

    def test_shell_trigger_and_scanner_accept_only_supported_suffixes(self) -> None:
        accepted = (
            "install.sh",
            ".github/scripts/check.sh",
            "packaging/templates/installer.sh.in",
        )
        rejected = (
            "src/collectors/freebsd.plugin/integrations/kern.ipc.shm.md",
            "packaging/checksums.sha256",
            "docs/example.sh.md",
            "scripts/shellscript",
        )

        for path in accepted:
            with self.subTest(path=path):
                self.assertTrue(shell_trigger_matches(path))
                self.assertTrue(shell_scanner_matches(path))

        for path in rejected:
            with self.subTest(path=path):
                self.assertFalse(shell_trigger_matches(path))
                self.assertFalse(shell_scanner_matches(path))

    def test_large_documentation_change_does_not_select_shellcheck(self) -> None:
        paths = (
            f"src/collectors/example/integrations/metric-{index}.shm.md"
            for index in range(20_000)
        )
        self.assertFalse(any(shell_trigger_matches(path) for path in paths))

    def test_workflows_use_the_tested_shell_contract(self) -> None:
        workflow = REVIEW_WORKFLOW.read_text(encoding="utf-8")
        shellcheck_step = workflow_step(workflow, "Run shellcheck")

        self.assertIn(r"grep -Eq '\.sh(\.in)?$'", workflow)
        self.assertEqual(literal_block(shellcheck_step, "pattern"), {"*.sh", "*.sh.in"})
        self.assertNotIn('pattern: "*.sh*"', workflow)

    def test_build_decisions_avoid_broad_go_triggers_and_filename_inventories(self) -> None:
        for workflow_path, build_step_name in BUILD_WORKFLOW_STEPS:
            workflow = workflow_path.read_text(encoding="utf-8")
            build_files_step = workflow_step(workflow, build_step_name)
            check_run_step = workflow_step(workflow, "Check Run")
            check_go_step = workflow_step(workflow, "Check Go")

            with self.subTest(workflow=workflow_path.name):
                self.assertTrue(
                    any("steps.check-build-files.outputs.any_modified" in line for line in check_run_step)
                )
                self.assertTrue(
                    any("steps.check-build-files.outputs.any_modified" in line for line in check_go_step)
                )
                self.assertNotIn("other_changed_files", workflow)
                self.assertTrue(
                    set(BROAD_GO_PATH_PATTERNS).isdisjoint(literal_block(build_files_step, "files"))
                )

    def test_go_workflow_owns_agent_go_validation(self) -> None:
        workflow = GO_TESTS_WORKFLOW.read_text(encoding="utf-8")
        check_files_step = workflow_step(workflow, "Check files")

        self.assertTrue(
            {
                ".github/scripts/test-go-build-matrix.py",
                ".github/scripts/summarize-go-test-json.py",
                ".github/scripts/test-go-test-timings.py",
                "src/go/**",
                "src/collectors/cgroups.plugin/cgroup-name/**",
                "src/collectors/ebpf.plugin/ebpfgo.plugin/**",
            }
            <= literal_block(check_files_step, "files")
        )
        self.assertIn("CGO_ENABLED=0 go build", workflow)
        self.assertIn("go test -json ./... -race", workflow)
        self.assertIn("name: Go build tests", workflow)


if __name__ == "__main__":
    unittest.main()
