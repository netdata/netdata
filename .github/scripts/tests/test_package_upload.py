# SPDX-License-Identifier: GPL-3.0-or-later
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


UPLOADER = Path(__file__).resolve().parents[1] / 'package-upload.sh'


class PackageUploadTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.output = self.root / 'calls'
        self.packages = self.root / 'input packages'
        self.packages.mkdir()
        self.stage = self.root / 'staging'
        self.stage.mkdir()
        rsync = self.root / 'rsync'
        rsync.write_text('''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
stage = Path(sys.argv[-2])
# rsync -p applies the transfer root's mode to the receiver inbox.
if stage.stat().st_mode & 0o777 != next(stage.iterdir()).stat().st_mode & 0o777:
    sys.exit(31)
files = {str(p.relative_to(stage)): p.read_text() for p in stage.rglob('*') if p.is_file()}
with open(os.environ['CAPTURE'], 'a') as log:
    print(json.dumps([sys.argv[1:-2], sys.argv[-1], files]), file=log)
sys.exit(int(os.environ.get('TRANSPORT_STATUS', 0)))
''')
        rsync.chmod(0o755)

    def submit(self, distro, arch, fmt, *args, host='first', repo='netdata/netdata', status=0):
        return subprocess.run(
            [UPLOADER, host, distro, arch, fmt, repo, *args], cwd=self.root,
            env={**os.environ, 'PATH': str(self.root) + os.pathsep + os.environ['PATH'],
                 'TMPDIR': str(self.stage), 'CAPTURE': str(self.output), 'TRANSPORT_STATUS': str(status)},
            capture_output=True, text=True,
        )

    def calls(self):
        return [json.loads(line) for line in self.output.read_text().splitlines()]

    def test_only_selected_files_reach_each_host_channel_and_phase(self):
        shared = self.packages / 'shared_all.deb'
        shared.write_text('canonical')
        agent = self.packages / 'netdata_amd64.deb'
        agent.write_text('native')
        self.assertEqual(self.submit('debian/trixie', '-', 'deb', '--new-files', shared).returncode, 0)
        self.assertEqual(self.submit('debian/trixie', '-', 'deb', '--files', agent,
                                     host='second', repo='netdata/netdata-edge').returncode, 0)
        shared_call, native_call = self.calls()
        self.assertIn('--ignore-existing', shared_call[0])
        self.assertNotIn('--ignore-existing', native_call[0])
        self.assertIn('L', shared_call[0][0])
        self.assertEqual(shared_call[1:], ['netdatabot@first:/home/netdatabot/incoming/netdata/netdata/',
                                          {'debian/trixie/shared_all.deb': 'canonical'}])
        self.assertEqual(native_call[1:], ['netdatabot@second:/home/netdatabot/incoming/netdata/netdata-edge/',
                                          {'debian/trixie/netdata_amd64.deb': 'native'}])
        self.assertEqual(list(self.stage.iterdir()), [])

    def test_existing_rpm_and_repoconfig_directory_callers(self):
        (self.packages / 'repo_all.deb').write_text('config')
        nested = self.packages / 'nested'
        nested.mkdir()
        (nested / 'netdata.rpm').write_text('rpm')
        self.assertEqual(self.submit('debian/trixie', 'amd64', 'deb', self.packages).returncode, 0)
        self.assertEqual(self.submit('el/10', 'aarch64', 'rpm', self.packages).returncode, 0)
        deb, rpm = self.calls()
        self.assertEqual(deb[2], {'debian/trixie/repo_all.deb': 'config'})
        self.assertEqual(rpm[2], {'el/10/aarch64/netdata.rpm': 'rpm'})

    @unittest.skipUnless(sys.platform.startswith('linux'), 'package host uses Linux coreutils')
    def test_concurrent_receipts_are_write_once_and_reusable(self):
        directory = self.root / 'package-receipts'
        script = UPLOADER.with_name('reserve-deb-checksums.sh')
        name = 'first_all.deb'
        second = 'second_all.deb'
        candidates = ['a' * 64, 'b' * 64] * 4

        def reserve(digest):
            return subprocess.run(['sh', script, directory, digest, name, 'c' * 64, second],
                                  capture_output=True, text=True)

        with ThreadPoolExecutor(max_workers=len(candidates)) as pool:
            results = list(pool.map(reserve, candidates))
        winner = (directory / (name + '.sha256')).read_text().strip()
        self.assertIn(winner, candidates)
        self.assertEqual((directory / (second + '.sha256')).read_text().strip(), 'c' * 64)
        self.assertEqual([r.returncode == 0 for r in results], [d == winner for d in candidates])
        self.assertEqual(reserve(winner).returncode, 0)
        self.assertEqual(list(directory.glob('.receipt.*')), [])

    def test_failed_transport_retains_status_and_cleans_staging(self):
        path = self.packages / 'pkg;literal_all.deb'
        path.write_text('payload')
        result = self.submit('debian/trixie', '-', 'deb', '--new-files', path, status=23)
        self.assertEqual(result.returncode, 23)
        self.assertIn('status 23', result.stderr)
        self.assertEqual(list(self.stage.iterdir()), [])
        self.assertEqual(self.calls()[0][2], {'debian/trixie/pkg;literal_all.deb': 'payload'})


if __name__ == '__main__':
    unittest.main()
