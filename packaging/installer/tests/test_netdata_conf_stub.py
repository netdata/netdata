# SPDX-License-Identifier: GPL-3.0-or-later
"""The installers create netdata.conf from the shipped stub and never download it."""
import os
from pathlib import Path
import re
import shlex
import stat
import subprocess
import tempfile
import unittest

REPO = Path(__file__).resolve().parents[3]
FUNCTIONS = REPO / 'packaging/installer/functions.sh'
SOURCE_INSTALLER = REPO / 'netdata-installer.sh'
STATIC_INSTALLER = REPO / 'packaging/makeself/install-or-update.sh'
WINDOWS_SCRIPT = REPO / 'packaging/windows/copy_files.ps1'
STUB = REPO / 'system/netdata.conf'
CONF = '${NETDATA_PREFIX}/etc/netdata/netdata.conf'


class NetdataConfStubTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='netdata-conf-stub-')
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.prefix = self.root / 'prefix with space'
        self.conf = self.prefix / 'etc/netdata/netdata.conf'
        self.stub = self.prefix / 'usr/lib/netdata/conf.d/netdata.conf'
        self.conf.parent.mkdir(parents=True)
        self.stub.parent.mkdir(parents=True)
        self.stub.write_bytes(STUB.read_bytes())
        # Any network client or wait the installer runs is recorded and does nothing.
        self.shims = self.root / 'shims'
        self.shims.mkdir()
        self.calls = self.root / 'calls'
        for tool in ('curl', 'wget', 'sleep'):
            shim = self.shims / tool
            shim.write_text('#!/bin/sh\necho "$0 $*" >> ' + shlex.quote(str(self.calls)) + '\nexit 0\n')
            shim.chmod(0o755)

    def run_shell(self, body):
        script = 'NETDATA_PREFIX=' + shlex.quote(str(self.prefix)) + '\n'
        script += '. ' + shlex.quote(str(FUNCTIONS)) + '\n' + body
        env = dict(os.environ, PATH=f'{self.shims}{os.pathsep}{os.environ["PATH"]}')
        return subprocess.run(['sh', '-c', script], cwd=self.root, env=env, text=True, capture_output=True)

    def create(self):
        return self.run_shell('create_netdata_conf "' + CONF + '" '
                              '"${NETDATA_PREFIX}/usr/lib/netdata/conf.d/netdata.conf"\n')

    def assert_no_network(self):
        self.assertFalse(self.calls.exists(), self.calls.read_text() if self.calls.exists() else '')

    def assert_is_stub(self):
        self.assertEqual(self.conf.read_bytes(), STUB.read_bytes())
        self.assertEqual(stat.S_IMODE(self.conf.stat().st_mode), 0o644)
        self.assertEqual(sorted(p.name for p in self.conf.parent.iterdir()), ['netdata.conf'])

    def test_missing_config_gets_the_stub(self):
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_is_stub()
        self.assert_no_network()

    def test_empty_config_gets_the_stub(self):
        self.conf.write_text('')
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_is_stub()
        self.assert_no_network()

    def test_existing_config_is_kept(self):
        self.conf.write_text('[global]\n    hostname = kept\n')
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.conf.read_text(), '[global]\n    hostname = kept\n')
        self.assert_no_network()

    def test_symlinked_empty_config_is_written_through(self):
        managed = self.root / 'managed.conf'
        managed.write_text('')
        self.conf.symlink_to(managed)
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.conf.is_symlink())
        self.assertEqual(managed.read_bytes(), STUB.read_bytes())
        self.assert_no_network()

    def test_dangling_symlink_config_is_written_through(self):
        managed = self.root / 'managed.conf'
        self.conf.symlink_to(managed)
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.conf.is_symlink())
        self.assertEqual(managed.read_bytes(), STUB.read_bytes())
        self.assert_no_network()

    def test_stub_configures_nothing(self):
        # A partial copy must stay harmless: every line is blank or a comment.
        for line in STUB.read_text().splitlines():
            self.assertTrue(line == '' or line.startswith('#'), line)

    def test_missing_stub_leaves_an_empty_config_and_warns(self):
        self.stub.unlink()
        result = self.create()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.conf.read_bytes(), b'')
        self.assertIn('netdata.conf', result.stderr)
        self.assertEqual(sorted(p.name for p in self.conf.parent.iterdir()), ['netdata.conf'])
        self.assert_no_network()

    def test_static_start_failure_still_leaves_the_stub(self):
        source = STATIC_INSTALLER.read_text()
        start = source.rindex('if [ ${STARTIT} -eq 0 ]; then')
        call = source.rfind('create_netdata_conf', 0, start)
        tail = source[source.rindex('\n', 0, call) + 1 if call != -1 else start:]
        body = 'STARTIT=1\nprogress() { :; }; netdata_banner() { :; }\nrestart_netdata() { return 38; }\n' + tail
        result = self.run_shell(body)
        self.assertEqual(result.returncode, 38, result.stderr)
        self.assert_is_stub()
        self.assert_no_network()

    def test_installers_never_download_netdata_conf(self):
        for path in (FUNCTIONS, SOURCE_INSTALLER, STATIC_INSTALLER, WINDOWS_SCRIPT):
            text = path.read_text()
            with self.subTest(path=path.name):
                self.assertIsNone(re.search(r'https?://\S*/netdata\.conf', text))
                self.assertNotIn('Invoke-WebRequest', text)

    def test_source_installer_creates_config_before_starting(self):
        text = SOURCE_INSTALLER.read_text()
        self.assertEqual(text.count('create_netdata_conf '), 1)
        self.assertLess(text.index('create_netdata_conf '), text.index('restart_netdata '))
        self.assertLess(text.index('cmake_install "${NETDATA_BUILD_DIR}"'), text.index('create_netdata_conf '))


if __name__ == '__main__':
    unittest.main()
