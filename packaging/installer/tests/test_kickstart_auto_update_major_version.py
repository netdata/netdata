# SPDX-License-Identifier: GPL-3.0-or-later
"""Offline validate_args tests for --auto-update vs --install-major-version."""
import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'kickstart.sh'
SOURCE = SCRIPT.read_text()
VALIDATE_ARGS = re.search(r'^validate_args\(\) \{\n.*?^\}\n', SOURCE, re.M | re.S).group()


class KickstartAutoUpdateMajorVersion(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='kickstart-auto-update-major-version-')
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)

    def run_validate(self, install_major_version=None, netdata_auto_updates='1'):
        # handle_major_version is stubbed out so this exercises only the AUTO_UPDATE decision in validate_args.
        setup = f'''
{VALIDATE_ARGS}
check_claim_opts() {{ :; }}
handle_major_version() {{ :; }}
warning() {{ echo "WARNING $*" >&2; }}
fatal() {{ echo "FATAL $*" >&2; exit 1; }}
INTERACTIVE=0
DRY_RUN=0
NETDATA_INSTALL_DEM_RUNTIME=0
ACTION=
NETDATA_REQUESTED_INSTALL_TYPE=
LOCAL_BUILD_OPTIONS=
STATIC_INSTALL_OPTIONS=
RELEASE_CHANNEL=default
DEFAULT_RELEASE_CHANNEL=stable
SELECTED_RELEASE_CHANNEL=stable
NETDATA_OFFLINE_INSTALL_SOURCE=
INSTALL_VERSION=
INSTALL_MAJOR_VERSION={shlex.quote(install_major_version or '')}
NETDATA_AUTO_UPDATES={shlex.quote(netdata_auto_updates)}
validate_args
printf 'AUTO_UPDATE=%s\\n' "$AUTO_UPDATE"
'''
        env = {k: v for k, v in os.environ.items() if not k.startswith('NETDATA_')}
        result = subprocess.run(['/bin/sh', '-c', setup], cwd=self.root, env=env, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def test_auto_update_with_major_version_pin_disables_auto_updates(self):
        result = self.run_validate(install_major_version='2')
        self.assertEqual(result.stdout, 'AUTO_UPDATE=0\n')
        self.assertIn('Forcibly disabling auto updates as a specific major version was requested.', result.stderr)

    def test_auto_update_without_major_version_pin_keeps_auto_updates_enabled(self):
        result = self.run_validate(install_major_version=None)
        self.assertEqual(result.stdout, 'AUTO_UPDATE=1\n')
        self.assertNotIn('Forcibly disabling auto updates', result.stderr)


if __name__ == '__main__':
    unittest.main()
