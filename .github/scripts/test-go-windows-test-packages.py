#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


SCRIPT = Path(__file__).resolve().parent / 'go-windows-test-packages.py'
MODULE = 'example.invalid/winsel'
# A stand-in for a module of WINDOWS_PATH_MODULES, replaced by a local directory so the test stays offline.
PATH_MODULE = 'github.com/netdata/plugin-ipc/src/go'
PATH_MODULE_PACKAGE = f'{PATH_MODULE}/pkg/netipc/service/transport'

GOOS_IMPORT = 'import "runtime"\n\n'
WINDOWS_EQUAL = f'{GOOS_IMPORT}var _ = runtime.GOOS == "windows"'


def goos_switch(case_list):
    return f'{GOOS_IMPORT}func f() {{\n\tswitch runtime.GOOS {{\n\tcase {case_list}:\n\t}}\n}}'


# Package directory -> file name -> (build constraint, package clause, imports[, source after the imports]).
SHARED = {
    'shared': {'shared.go': ('', 'shared', []), 'shared_test.go': ('', 'shared', [])},
    # The Windows build only drops a file: nothing in it is Windows-specific.
    'linuxonly': {'common.go': ('', 'linuxonly', []), 'common_linux.go': ('', 'linuxonly', [])},
    # CMake builds these only on Linux (LINUX_ONLY): their `!linux` fallbacks never ship on Windows.
    'cmd/demplugin': {'main_linux.go': ('', 'main', []), 'main_other.go': ('!linux', 'main', [])},
    'plugin/dem/runner': {'root_linux.go': ('', 'runner', []), 'root_other.go': ('!linux', 'runner', [])},
    # Not run-time Windows branches: a test-only check, other OS names, "windows" without runtime.GOOS, a check
    # outside the Windows build, and a Linux-only directory.
    'goostest': {'common.go': ('', 'goostest', []), 'common_test.go': ('', 'goostest', [], WINDOWS_EQUAL)},
    'goosother': {'common.go': ('', 'goosother', [], goos_switch('"aix"') + '\nvar _ = runtime.GOOS == "linux"')},
    'windowsname': {'common.go': ('', 'windowsname', [], 'var _ = "windows"')},
    'gooslinux': {'common.go': ('', 'gooslinux', []), 'common_linux.go': ('', 'gooslinux', [], WINDOWS_EQUAL)},
    'plugin/dem/check': {'check.go': ('', 'check', [], WINDOWS_EQUAL)},
    # Not imports of a WINDOWS_PATH_MODULES package by a non-test file: a test-only import and a Linux-only directory.
    'ipctest': {'common.go': ('', 'ipctest', []), 'common_test.go': ('', 'ipctest', [PATH_MODULE_PACKAGE])},
    'plugin/dem/ipc': {'ipc.go': ('', 'ipc', [PATH_MODULE_PACKAGE])},
    # Shares a name prefix with a WINDOWS_REQUIRED directory but is not inside it.
    'plugin/hax': {'common.go': ('', 'hax', [])},
}
WINDOWS_SPECIFIC = {
    'suffix': {'common.go': ('', 'suffix', []), 'common_windows.go': ('', 'suffix', [])},
    'tagged': {'common.go': ('', 'tagged', []), 'tagged.go': ('windows', 'tagged', [])},
    'fallback': {'common_unix.go': ('unix', 'fallback', []), 'common_other.go': ('!unix', 'fallback', [])},
    'testonly': {'common.go': ('', 'testonly', []), 'common_windows_test.go': ('', 'testonly', [])},
    'xtest': {'common.go': ('', 'xtest', []), 'external_windows_test.go': ('', 'xtest_test', [])},
    'windowsonly': {'only_windows.go': ('', 'windowsonly', [])},
    # Shares a name prefix with a Linux-only directory but is not inside it.
    'plugin/demo': {'common.go': ('', 'demo', []), 'common_windows.go': ('', 'demo', [])},
}
# Same files on Linux and Windows, but a run-time check picks a Windows code path.
RUNTIME_WINDOWS = {
    'goosequal': {'common.go': ('', 'goosequal', [], WINDOWS_EQUAL)},
    'goosnotequal': {'common.go': ('', 'goosnotequal', [], f'{GOOS_IMPORT}var _ = runtime.GOOS != "windows"')},
    'goosreversed': {'common.go': ('', 'goosreversed', [], f'{GOOS_IMPORT}var _ = "windows"==runtime.GOOS')},
    'goosswitch': {'common.go': ('', 'goosswitch', [], goos_switch('"darwin", "windows"'))},
    'goosswitchlines': {'common.go': ('', 'goosswitchlines', [], goos_switch('"darwin",\n\t\t"windows"'))},
    'goosswitchcomment': {'common.go': ('', 'goosswitchcomment', [],
                                        goos_switch('"darwin", // Desktop OS: Apple\n\t\t"windows"'))},
    'goosvariable': {'common.go': ('', 'goosvariable', [],
                                   f'{GOOS_IMPORT}var goos = runtime.GOOS\n\nvar _ = goos == "windows"')},
}
# Same files on Linux and Windows, but an imported module picks the Windows code path (WINDOWS_PATH_MODULES).
PATH_MODULE_IMPORTERS = {
    'ipcuser': {'common.go': ('', 'ipcuser', [PATH_MODULE_PACKAGE])},
}
# Same files on Linux and Windows, but the directory is listed in WINDOWS_REQUIRED (the entry and a package below it).
REQUIRED = {
    'cmd/haplugin': {'main.go': ('', 'main', [])},
    'pkg/executable': {'executable.go': ('', 'executable', [])},
    'plugin/framework/ownershipunit': {'resolve.go': ('', 'ownershipunit', [])},
    'plugin/ha/collector/group': {'group.go': ('', 'group', [])},
}


def write_module(root, packages):
    (root / 'go.mod').write_text(
        f'module {MODULE}\n\ngo 1.22\n\nrequire {PATH_MODULE} v0.0.0\n\nreplace {PATH_MODULE} => ./pathmodule\n',
        encoding='utf-8')
    # A nested module: ./... of the test module does not list its packages.
    transport = root / 'pathmodule' / 'pkg' / 'netipc' / 'service' / 'transport'
    transport.mkdir(parents=True)
    (root / 'pathmodule' / 'go.mod').write_text(f'module {PATH_MODULE}\n\ngo 1.22\n', encoding='utf-8')
    (transport / 'transport.go').write_text('package transport\n', encoding='utf-8')
    for directory, files in packages.items():
        (root / directory).mkdir(parents=True)
        for name, (constraint, package, imports, *source) in files.items():
            lines = [f'//go:build {constraint}', ''] if constraint else []
            lines.append(f'package {package}')
            lines.extend(f'import _ "{path}"' for path in imports)
            lines.extend(source)
            (root / directory / name).write_text('\n'.join(lines) + '\n', encoding='utf-8')


class GoWindowsTestPackagesTest(unittest.TestCase):
    def select(self, packages):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        write_module(root, packages)
        # Offline and independent of the caller's workspace and toolchain settings.
        env = dict(os.environ, GOTOOLCHAIN='local', GOWORK='off', GOFLAGS='', GOPROXY='off')
        # Bytes, not text: the workflow reads the output with `mapfile -t`, so the line ending is part of the contract.
        result = subprocess.run([sys.executable, str(SCRIPT), str(root)], env=env, capture_output=True)
        result.stderr = result.stderr.decode()
        return result

    def test_selects_packages_with_windows_specific_files(self):
        result = self.select(SHARED | WINDOWS_SPECIFIC)
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = sorted(f'{MODULE}/{name}' for name in WINDOWS_SPECIFIC)
        self.assertEqual(result.stdout, ''.join(f'{path}\n' for path in expected).encode())

    def test_selects_packages_with_runtime_windows_checks(self):
        result = self.select(SHARED | RUNTIME_WINDOWS)
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = sorted(f'{MODULE}/{name}' for name in RUNTIME_WINDOWS)
        self.assertEqual(result.stdout, ''.join(f'{path}\n' for path in expected).encode())

    def test_selects_importers_of_windows_path_modules(self):
        result = self.select(SHARED | PATH_MODULE_IMPORTERS)
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = sorted(f'{MODULE}/{name}' for name in PATH_MODULE_IMPORTERS)
        self.assertEqual(result.stdout, ''.join(f'{path}\n' for path in expected).encode())

    def test_selects_windows_required_directories(self):
        result = self.select(SHARED | REQUIRED)
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = sorted(f'{MODULE}/{name}' for name in REQUIRED)
        self.assertEqual(result.stdout, ''.join(f'{path}\n' for path in expected).encode())

    def test_empty_selection_fails(self):
        result = self.select(SHARED)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, b'')
        self.assertIn('no package has Windows-specific Go code', result.stderr)

    def test_windows_load_error_fails(self):
        broken = {'broken': {
            'common.go': ('', 'broken', []),
            'broken_windows.go': ('', 'broken', [f'{MODULE}/missing']),
        }}
        result = self.select(SHARED | WINDOWS_SPECIFIC | broken)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, b'')
        self.assertIn('go list failed', result.stderr)
        self.assertIn(f'{MODULE}/missing', result.stderr)


if __name__ == '__main__':
    unittest.main()
