# SPDX-License-Identifier: GPL-3.0-or-later
"""Offline kickstart --install-major-version tests; remote lookups are served from a stubbed URL table."""
import os
from pathlib import Path
import re
import shlex
import socket
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'kickstart.sh'
SOURCE = SCRIPT.read_text()
FUNCTION_NAMES = ('get_actual_version', 'validate_major_version', 'handle_major_version', 'handle_http_status',
                  'handle_curl_result', 'warning', 'deferred_warnings', 'update')
FUNCTIONS = '\n'.join(re.search(r'^' + name + r'\(\) \{\n.*?^}', SOURCE, re.M | re.S).group()
                      for name in FUNCTION_NAMES)
FLOW_FUNCTION_NAMES = ('release_channel_for_version', 'adjust_release_channel_for_version', 'main', 'update',
                       'validate_major_version', 'validate_version_pin_conflicts', 'set_default_auto_update',
                       'resolve_major_version', 'validate_args')
FLOW_FUNCTIONS = '\n'.join(re.search(r'^' + name + r'\(\) \{\n.*?^}', SOURCE, re.M | re.S).group()
                           for name in FLOW_FUNCTION_NAMES)
CONSTANTS = '\n'.join(re.findall(r'^RELEASE_ARTIFACT_URL_PREFIX=.*$', SOURCE, re.M))


# Published Version files that are not exactly one version line.
INVALID_VERSION_FILES = {
    'empty': '',
    'whitespace only': ' \t\n\n',
    'HTML': '<html>\n',
    'two lines': 'v2.12.3\nv2.12.4\n',
    'trailing blank line': 'v2.12.3\n\n',
    'trailing whitespace-only line': 'v2.12.3\n \t\n',
    'truncated HTML': '2.<html>\n',
}

NO_METADATA_WARNING = ("WARNING No version metadata for major version '{}' is published in the '{}' channel. "
                       'Continuing the install with the latest version instead.')


def version_url(channel, release):
    return f'https://artifacts.netdata.cloud/{channel}/{release}/Version'


def url_key(url):
    # Must match url_key() in the shell stubs below.
    return re.sub(r'[^A-Za-z0-9]', '_', url)


class KickstartMajorVersion(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='kickstart-major-version-')
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.runs = 0

    def run_major(self, table, major, selected='stable', release_channel='default', version='', success=True,
                  assume_present=None, download_status=1, interactive=False):
        """Run handle_major_version with a {url: (check_status, content)} table.

        check_status is the return code of the stubbed check_for_remote_file, which uses the real handlers for
        1 (not found), 6 (server error) and 52 (fatal curl error); content None means downloading the URL fails with
        download_status (1 uses the real curl/HTTP handlers for a 404).
        Returns the process result and the list of requested URLs.
        """
        self.runs += 1
        work = self.root / f'run{self.runs}'
        (work / 'table').mkdir(parents=True)
        for url, (status, content) in table.items():
            (work / 'table' / f'{url_key(url)}.status').write_text(str(status))
            if content is not None:
                (work / 'table' / f'{url_key(url)}.content').write_text(content)

        setup = f'''
{CONSTANTS}
{FUNCTIONS}
fatal() {{ echo "FATAL $*" >&2; exit 1; }}
warning() {{ echo "WARNING $*" >&2; }}
progress() {{ :; }}
confirm() {{ echo "CONFIRM $*" >&2; return 1; }}
set_tmpdir() {{ :; }}
url_key() {{ printf '%s' "$1" | tr -c 'A-Za-z0-9' '_'; }}
check_for_remote_file() {{
  echo "check $1" >> urls
  key="$(url_key "$1")"
  [ -f "table/$key.status" ] || return 99
  status="$(cat "table/$key.status")"
  case "$status" in
    1) handle_http_status 404 "$1" "checking for remote file at"; return "$?" ;;
    6) handle_http_status 503 "$1" "checking for remote file at"; return "$?" ;;
    52) handle_curl_result 52 "$1" "" "checking for remote file at" ;;
  esac
  return "$status"
}}
download() {{
  echo "download $1 $3" >> urls
  key="$(url_key "$1")"
  if [ ! -f "table/$key.content" ]; then
    if [ {download_status} -eq 1 ]; then
      echo 404 > "$tmpdir/download.log"
      handle_curl_result 22 "$1" "$tmpdir/download.log" downloading "$2"
      return "$?"
    fi
    return {download_status}
  fi
  cp "table/$key.content" "$2"
}}
INTERACTIVE={int(interactive)}
DRY_RUN=0
tmpdir="$PWD"
RELEASE_CHANNEL={shlex.quote(release_channel)}
SELECTED_RELEASE_CHANNEL={shlex.quote(selected)}
INSTALL_MAJOR_VERSION={shlex.quote(major)}
INSTALL_VERSION={shlex.quote(version)}
handle_major_version
printf 'INSTALL_VERSION=%s\\n' "$INSTALL_VERSION"
'''
        env = {k: v for k, v in os.environ.items() if not k.startswith('NETDATA_')}
        if assume_present is not None:
            env['NETDATA_ASSUME_REMOTE_FILES_ARE_PRESENT'] = assume_present
        result = subprocess.run(['/bin/sh', '-c', setup], cwd=work, env=env, text=True, capture_output=True)
        if success:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout)
        urls_file = work / 'urls'
        urls = urls_file.read_text().splitlines() if urls_file.exists() else []
        return result, urls

    def run_update(self, install_version='', install_major_version='', updater_status=0):
        """Run update() with a stubbed updater; returns the process result and privileged calls."""
        self.runs += 1
        work = self.root / f'run{self.runs}'
        work.mkdir(parents=True)
        setup = f'''
{FUNCTIONS}
fatal() {{ echo "FATAL $*" >&2; exit 1; }}
warning() {{ echo "WARNING $*" >&2; }}
progress() {{ :; }}
run_as_root() {{ echo "run_as_root $*" >> calls; return {updater_status}; }}
run_script() {{ echo "run_script $*" >> calls; return 0; }}
ndprefix=/fixture
DRY_RUN=0
INTERACTIVE=0
NETDATA_OFFLINE_INSTALL_SOURCE=
INSTALL_VERSION={shlex.quote(install_version)}
INSTALL_MAJOR_VERSION={shlex.quote(install_major_version)}
update
'''
        result = subprocess.run(['/bin/sh', '-c', setup], cwd=work, text=True, capture_output=True)
        calls_file = work / 'calls'
        calls = calls_file.read_text().splitlines() if calls_file.exists() else []
        return result, calls

    def test_version_pin_is_rejected_for_existing_install_update(self):
        for name, kwargs in {
            'exact version': {'install_version': '2.12.3'},
            'major version': {'install_major_version': '2'},
        }.items():
            with self.subTest(name):
                result, calls = self.run_update(**kwargs)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn('not supported when updating an existing installation', result.stderr)
                self.assertFalse(any(call.startswith('run_script ') for call in calls), calls)

    def test_version_pin_is_rejected_before_updater_availability(self):
        result, calls = self.run_update(install_version='2.12.3', updater_status=1)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('not supported when updating an existing installation', result.stderr)
        self.assertFalse(any(call.startswith('run_as_root test -x ') for call in calls), calls)

    def test_unpinned_existing_install_update_invokes_updater(self):
        result, calls = self.run_update()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('run_script /fixture/usr/libexec/netdata/netdata-updater.sh '
                      '--non-interactive --not-running-from-cron', calls)

    def run_install_flow(self, existing_install, action='', offline_source=False):
        """Run validate_args+main with install state stubs and return the result and operation order."""
        self.runs += 1
        work = self.root / f'run{self.runs}'
        work.mkdir(parents=True)
        offline = str(work) if offline_source else ''
        if offline_source:
            (work / 'channel').write_text('nightly\n')
        if existing_install:
            existing_handler = 'update\n  echo after-update >> order\n  exit 0'
        else:
            existing_handler = 'return 0'
        setup = f'''
{FLOW_FUNCTIONS}
fatal() {{ echo "FATAL $*" >&2; exit 1; }}
warning() {{ echo "WARNING $*" >&2; }}
progress() {{ :; }}
confirm() {{ return 1; }}
check_claim_opts() {{ :; }}
set_tmpdir() {{ :; }}
run_as_root() {{ echo "run_as_root $*" >> order; return 0; }}
run_script() {{ echo "run_script $*" >> order; return 0; }}
handle_major_version() {{ echo resolve-major >> order; INSTALL_VERSION=2.12.3; }}
handle_existing_install() {{
  echo existing-install >> order
  {existing_handler}
}}
install_on_linux() {{ echo install >> order; }}
uninstall() {{ echo uninstall >> order; }}
claim() {{ :; }}
save_release_channel() {{ :; }}
set_auto_updates() {{ :; }}
install_dem_runtime() {{ :; }}
deferred_warnings() {{ :; }}
success_banner() {{ :; }}
telemetry_event() {{ :; }}
cleanup() {{ :; }}
ACTION={shlex.quote(action)}
INSTALL_VERSION=
INSTALL_MAJOR_VERSION=2
NETDATA_INSTALL_DEM_RUNTIME=0
NETDATA_REQUESTED_INSTALL_TYPE=
NETDATA_OFFLINE_INSTALL_SOURCE={shlex.quote(offline)}
LOCAL_BUILD_OPTIONS=
STATIC_INSTALL_OPTIONS=
RELEASE_CHANNEL=default
DEFAULT_RELEASE_CHANNEL=nightly
NETDATA_AUTO_UPDATES=default
INTERACTIVE=0
DRY_RUN=0
ndprefix=/fixture
SYSTYPE=Linux
NETDATA_CLAIM_TOKEN=
validate_args
main
'''
        result = subprocess.run(['/bin/sh', '-c', setup], cwd=work, text=True, capture_output=True)
        order_file = work / 'order'
        order = order_file.read_text().splitlines() if order_file.exists() else []
        return result, order

    def test_existing_install_rejects_major_pin_before_remote_resolution(self):
        result, order = self.run_install_flow(existing_install=True)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('not supported when updating an existing installation', result.stderr)
        self.assertEqual(order, ['existing-install'])

    def test_fresh_install_resolves_major_pin_after_existing_install_check(self):
        result, order = self.run_install_flow(existing_install=False)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(order, ['existing-install', 'resolve-major', 'install'])

    def test_reinstall_clean_resolves_major_pin_once_before_uninstall(self):
        result, order = self.run_install_flow(existing_install=False, action='reinstall-clean')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(order, ['resolve-major', 'uninstall', 'existing-install', 'install'])

    def test_reinstall_clean_checks_resolved_pin_conflict_before_uninstall(self):
        result, order = self.run_install_flow(existing_install=False, action='reinstall-clean', offline_source=True)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('Specifying an install version alongside an offline install source is not supported.',
                      result.stderr)
        self.assertEqual(order, ['resolve-major'])

    def run_resolve(self, auto_updates='default', offline_source=False):
        """Run resolve_major_version with resolution stubbed; returns the process result."""
        self.runs += 1
        work = self.root / f'run{self.runs}'
        work.mkdir(parents=True)
        offline = str(self.root) if offline_source else ''
        setup = f'''
{FLOW_FUNCTIONS}
fatal() {{ echo "FATAL $*" >&2; exit 1; }}
handle_major_version() {{ INSTALL_VERSION=2.12.3; }}
INSTALL_MAJOR_VERSION=2
INSTALL_VERSION=
NETDATA_OFFLINE_INSTALL_SOURCE={shlex.quote(offline)}
NETDATA_AUTO_UPDATES={shlex.quote(auto_updates)}
case "$NETDATA_AUTO_UPDATES" in
  1) AUTO_UPDATE=1 ;;
  0) AUTO_UPDATE=0 ;;
esac
resolve_major_version
printf 'AUTO_UPDATE=%s\\n' "$AUTO_UPDATE"
'''
        return subprocess.run(['/bin/sh', '-c', setup], cwd=work, text=True, capture_output=True)

    def test_resolved_major_pin_keeps_default_auto_updates_disabled(self):
        result = self.run_resolve()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout, 'AUTO_UPDATE=0\n')

    def test_resolved_major_pin_preserves_explicit_auto_update_choice(self):
        result = self.run_resolve(auto_updates='1')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout, 'AUTO_UPDATE=1\n')

    def test_resolved_major_pin_still_conflicts_with_offline_source(self):
        result = self.run_resolve(offline_source=True)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('Specifying an install version alongside an offline install source is not supported.',
                      result.stderr)

    def test_stable_uses_major_version_file(self):
        url = version_url('stable', '2')
        result, urls = self.run_major({url: (0, 'v2.12.3\n')}, '2')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.3\n')
        self.assertEqual(urls, [f'check {url}', f'download {url} force'])

    def test_nightly_falls_back_to_latest(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (0, 'v2.12.0-653-nightly\n')}, '2', selected='nightly')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.0-653-nightly\n')
        self.assertEqual(urls, [f'check {major}', f'check {latest}', f'download {latest} force'])

    def test_latest_of_another_major_continues_with_latest_version(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (0, 'v3.0.0-1-nightly\n')}, '2', selected='nightly')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=\n')
        self.assertIn(NO_METADATA_WARNING.format('2', 'nightly'), result.stderr)
        self.assertEqual(urls, [f'check {major}', f'check {latest}', f'download {latest} force'])

    def test_stable_latest_of_another_major_continues_with_latest_version(self):
        major, latest = version_url('stable', '1'), version_url('stable', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (0, 'v2.12.3\n')}, '1')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=\n')
        self.assertIn(NO_METADATA_WARNING.format('1', 'stable'), result.stderr)
        self.assertEqual(urls, [f'check {major}', f'check {latest}', f'download {latest} force'])

    def test_latest_of_another_major_asks_when_interactive(self):
        major, latest = version_url('stable', '1'), version_url('stable', 'latest')
        result, _ = self.run_major({major: (1, None), latest: (0, 'v2.12.3\n')}, '1', interactive=True, success=False)
        self.assertIn("CONFIRM No version metadata for major version '1' is published in the 'stable' channel. "
                      'Attempting to install will use the latest version available overall.', result.stderr)
        self.assertIn('F0519', result.stderr)

    def test_major_version_file_of_another_major_is_fatal(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        result, urls = self.run_major({major: (0, 'v3.0.0\n'), latest: (0, 'v2.12.3\n')}, '2', success=False)
        self.assertIn('F0517', result.stderr)
        self.assertIn("channel 'stable'", result.stderr)
        self.assertEqual(urls, [f'check {major}', f'download {major} force'])

    def test_missing_major_version_file_and_latest_are_fatal(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (1, None)}, '2', success=False)
        self.assertIn('F0517', result.stderr)
        self.assertEqual(urls, [f'check {major}', f'check {latest}'])
        self.assertNotIn(f'File not found when checking for remote file at {major}', result.stderr)
        self.assertIn(f'File not found when checking for remote file at {latest}', result.stderr)

    def test_invalid_latest_version_file_is_fatal(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        for name, content in INVALID_VERSION_FILES.items():
            with self.subTest(name):
                result, urls = self.run_major({major: (1, None), latest: (0, content)}, '2', success=False)
                self.assertIn('F0517', result.stderr)
                self.assertEqual(urls, [f'check {major}', f'check {latest}', f'download {latest} force'])

    def test_invalid_major_version_file_is_fatal_without_latest_lookup(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        for name, content in INVALID_VERSION_FILES.items():
            with self.subTest(name):
                result, urls = self.run_major({major: (0, content), latest: (0, 'v2.12.3\n')}, '2', success=False)
                self.assertIn('F0517', result.stderr)
                self.assertEqual(urls, [f'check {major}', f'download {major} force'])

    def test_missing_major_version_file_is_not_warned_about(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        result, _ = self.run_major({major: (1, None), latest: (0, 'v2.12.3\n')}, '2')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.3\n')
        self.assertEqual(result.stderr, '')

    def test_major_version_check_fatal_error_is_still_reported(self):
        major = version_url('stable', '2')
        result, urls = self.run_major({major: (52, None)}, '2', success=False)
        self.assertIn(f'FATAL Unknown error when checking for remote file at {major} F0520', result.stderr)
        self.assertIn('F0517', result.stderr)
        self.assertEqual(urls, [f'check {major}'])

    def test_not_found_warning_suppression_does_not_defer_or_leak(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        setup = f'''
{FUNCTIONS}
TERM_WIDTH=1
NETDATA_WARNINGS=
NETDATA_QUIET_NOT_FOUND=1
handle_http_status 404 {shlex.quote(major)} 'checking for remote file at'
[ "$?" -eq 1 ] || exit 9
[ -z "$NETDATA_WARNINGS" ] || exit 9
deferred_warnings
unset NETDATA_QUIET_NOT_FOUND
handle_http_status 404 {shlex.quote(latest)} 'checking for remote file at'
[ "$?" -eq 1 ] || exit 9
deferred_warnings
printf '%s\\n' "$NETDATA_WARNINGS"
'''
        env = {k: v for k, v in os.environ.items() if not k.startswith('NETDATA_')}
        result = subprocess.run(['/bin/sh', '-c', setup], cwd=self.root, env=env, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn(major, result.stdout + result.stderr)
        self.assertIn(f'File not found when checking for remote file at {latest}', result.stdout)
        self.assertEqual(result.stderr.count(f'File not found when checking for remote file at {latest}'), 2)

    def test_major_version_check_server_error_is_still_warned_about(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        cases = {
            'major file check': ({major: (6, None)}, major),
            'latest check': ({major: (1, None), latest: (6, None)}, latest),
        }
        for name, (table, failed_url) in cases.items():
            with self.subTest(name):
                result, _ = self.run_major(table, '2', success=False)
                self.assertIn(f'WARNING Server returned 503 when checking for remote file at {failed_url}',
                              result.stderr)
                self.assertIn('F0517', result.stderr)

    def test_preview_falls_back_to_latest(self):
        major, latest = version_url('preview', '2'), version_url('preview', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (0, 'v2.12.2\n')}, '2', selected='preview')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.2\n')
        self.assertEqual(urls, [f'check {major}', f'check {latest}', f'download {latest} force'])

    def test_lookup_failure_is_fatal_when_not_interactive(self):
        major, latest = version_url('stable', '2'), version_url('stable', 'latest')
        cases = {
            'major file check fails': ({major: (2, None)}, [f'check {major}']),
            'latest check fails': ({major: (1, None), latest: (2, None)}, [f'check {major}', f'check {latest}']),
            'major download fails': ({major: (0, None)}, [f'check {major}', f'download {major} force']),
            'latest download fails': (
                {major: (1, None), latest: (0, None)},
                [f'check {major}', f'check {latest}', f'download {latest} force']),
        }
        for name, (table, expected_urls) in cases.items():
            with self.subTest(name):
                result, urls = self.run_major(table, '2', success=False)
                self.assertIn('F0517', result.stderr)
                self.assertIn("channel 'stable'", result.stderr)
                self.assertEqual(urls, expected_urls)

    # With NETDATA_ASSUME_REMOTE_FILES_ARE_PRESENT, check_for_remote_file returns 0 without probing, so a
    # missing per-major file only shows up as a failed download (status 0, no content in the stub table).
    def test_assumed_present_major_download_failure_falls_back_to_latest(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (0, None), latest: (0, 'v2.12.0-653-nightly\n')}, '2',
                                      selected='nightly', assume_present='1')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.0-653-nightly\n')
        self.assertEqual(result.stderr, '')
        self.assertEqual(urls, [f'check {major}', f'download {major} force',
                                f'check {latest}', f'download {latest} force'])

    def test_major_download_not_found_after_successful_check_is_warned_about(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (0, None), latest: (0, 'v2.12.0-653-nightly\n')}, '2',
                                      selected='nightly', success=False)
        self.assertIn(f'WARNING File not found when downloading {major}', result.stderr)
        self.assertIn('F0517', result.stderr)
        self.assertEqual(urls, [f'check {major}', f'download {major} force'])

    def test_assumed_present_major_and_latest_download_failures_are_fatal(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (0, None), latest: (0, None)}, '2', selected='nightly',
                                      success=False, assume_present='1')
        self.assertIn('F0517', result.stderr)
        self.assertIn("channel 'nightly'", result.stderr)
        self.assertNotIn(f'File not found when downloading {major}', result.stderr)
        self.assertIn(f'File not found when downloading {latest}', result.stderr)
        self.assertEqual(urls, [f'check {major}', f'download {major} force',
                                f'check {latest}', f'download {latest} force'])

    def test_assumed_present_major_download_failure_with_latest_of_another_major(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (0, None), latest: (0, 'v3.0.0-1-nightly\n')}, '2',
                                      selected='nightly', assume_present='1')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=\n')
        self.assertIn(NO_METADATA_WARNING.format('2', 'nightly'), result.stderr)
        self.assertEqual(urls, [f'check {major}', f'download {major} force',
                                f'check {latest}', f'download {latest} force'])

    def test_assumed_present_major_download_errors_are_fatal(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        cases = {
            'connection error': 2,
            'TLS error': 3,
            'HTTP client error': 5,
            'HTTP server error': 6,
        }
        for name, status in cases.items():
            with self.subTest(name):
                result, urls = self.run_major({major: (0, None), latest: (0, 'v3.0.0-1-nightly\n')}, '2',
                                              selected='nightly', success=False, assume_present='1',
                                              download_status=status)
                self.assertIn('F0517', result.stderr)
                self.assertIn("channel 'nightly'", result.stderr)
                self.assertEqual(urls, [f'check {major}', f'download {major} force'])

    def test_empty_assume_present_major_download_not_found_is_fatal(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (0, None), latest: (0, 'v3.0.0-1-nightly\n')}, '2',
                                      selected='nightly', success=False, assume_present='', download_status=1)
        self.assertIn('F0517', result.stderr)
        self.assertIn("channel 'nightly'", result.stderr)
        self.assertIn(f'WARNING File not found when downloading {major}', result.stderr)
        self.assertEqual(urls, [f'check {major}', f'download {major} force'])

    def test_resolved_channel_is_used(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        result, urls = self.run_major({major: (1, None), latest: (0, 'v2.12.0-653-nightly\n')}, '2',
                                      selected='nightly', release_channel='default')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=2.12.0-653-nightly\n')
        self.assertTrue(urls)
        for url in urls:
            self.assertIn('/nightly/', url)
            self.assertNotIn('/default/', url)

    def test_leading_v_in_major_version_is_accepted(self):
        url = version_url('stable', '2')
        table = {url: (0, 'v2.12.3\n')}
        plain, plain_urls = self.run_major(table, '2')
        prefixed, prefixed_urls = self.run_major(table, 'v2')
        self.assertEqual(prefixed.stdout, 'INSTALL_VERSION=2.12.3\n')
        self.assertEqual(prefixed.stdout, plain.stdout)
        self.assertEqual(prefixed_urls, plain_urls)
        self.assertEqual(prefixed_urls, [f'check {url}', f'download {url} force'])

    def test_invalid_major_version_is_fatal(self):
        for major in ('2/../x', 'v', 'vv2', '2.1', 'abc', '2 ', '0', 'v0', '02', 'v02'):
            with self.subTest(major=major):
                result, urls = self.run_major({}, major, success=False)
                self.assertIn('F0533', result.stderr)
                self.assertEqual(urls, [])

    def test_multi_digit_major_version_is_accepted(self):
        url = version_url('stable', '10')
        result, urls = self.run_major({url: (0, 'v10.2.3\n')}, '10')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=10.2.3\n')
        self.assertEqual(urls, [f'check {url}', f'download {url} force'])

    def test_empty_major_version_does_nothing(self):
        result, urls = self.run_major({}, '', version='keep')
        self.assertEqual(result.stdout, 'INSTALL_VERSION=keep\n')
        self.assertEqual(urls, [])

    def test_version_file_content_is_not_mangled(self):
        major, latest = version_url('nightly', '2'), version_url('nightly', 'latest')
        contents = {
            'v inside the version': ('v2.12.0-1-dev\n', '2.12.0-1-dev'),
            'surrounding whitespace': ('  v2.12.0-1-dev \t\n', '2.12.0-1-dev'),
            'no trailing newline': ('v2.12.0-1-dev', '2.12.0-1-dev'),
            'no leading v': ('2.12.0-1-dev\n', '2.12.0-1-dev'),
            'CRLF line ending': ('v2.12.3\r\n', '2.12.3'),
        }
        for name, (content, expected) in contents.items():
            with self.subTest(name):
                result, _ = self.run_major({major: (1, None), latest: (0, content)}, '2', selected='nightly')
                self.assertEqual(result.stdout, f'INSTALL_VERSION={expected}\n')


class KickstartMajorVersionCLI(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='kickstart-major-version-cli-')
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        # Reserving a non-listening port prevents another process from taking the proxy address.
        self.proxy = socket.socket()
        self.addCleanup(self.proxy.close)
        self.proxy.bind(('127.0.0.1', 0))
        proxy_url = f'http://127.0.0.1:{self.proxy.getsockname()[1]}'
        self.env = {k: v for k, v in os.environ.items() if not k.startswith('NETDATA_')}
        for name in ('http_proxy', 'https_proxy', 'ftp_proxy', 'all_proxy'):
            self.env[name] = self.env[name.upper()] = proxy_url
        self.env['no_proxy'] = self.env['NO_PROXY'] = ''
        self.env['INSTALL_VERSION'] = ''
        self.env['TERM'] = 'dumb'

    def assert_rejected(self, values, message):
        result = subprocess.run(
            ['sh', str(SCRIPT), '--dry-run', '--non-interactive', '--disable-telemetry',
             '--install-major-version', *values],
            cwd=self.root, env=self.env, text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertEqual(result.stdout, '')
        # fatal() prints the validation message; the F-code is only passed to telemetry.
        self.assertIn(f'ABORTED  {message}', result.stderr)
        self.assertNotIn('Failed to connect to remote host', result.stderr)
        self.assertNotIn('Could not determine the latest release', result.stderr)

    def test_missing_major_version_is_rejected_before_network(self):
        self.assert_rejected([], "The --install-major-version option requires a major version, "
                                 "for example '2' or 'v2'.")

    def test_empty_major_version_is_rejected_before_network(self):
        self.assert_rejected([''], "The --install-major-version option requires a major version, "
                                   "for example '2' or 'v2'.")

    def test_leading_zero_major_version_is_rejected_before_network(self):
        self.assert_rejected(['02'], "Invalid major version '02'. It must be a number, for example '2' or 'v2'.")

    def test_leading_v_zero_major_version_is_rejected_before_network(self):
        self.assert_rejected(['v02'], "Invalid major version 'v02'. It must be a number, for example '2' or 'v2'.")


if __name__ == '__main__':
    unittest.main()
