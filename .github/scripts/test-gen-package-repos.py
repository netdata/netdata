#!/usr/bin/env python3

import contextlib
import io
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, patch
from urllib.error import HTTPError, URLError

from ruamel.yaml import YAML

SCRIPTS = Path(__file__).resolve().parent
ROOT = SCRIPTS.parents[1]
WORKFLOW = YAML(typ='safe').load(SCRIPTS.parent / 'workflows/packaging.yml')


def step(job, name):
    return next(s for s in WORKFLOW['jobs'][job]['steps'] if s['name'] == name)


class PackageReposTest(unittest.TestCase):
    def generate(self, stable, preview, error=None):
        response = MagicMock()
        response.__enter__.return_value.read.return_value = preview.encode()
        output = io.StringIO()
        with patch('sys.argv', ['gen-package-repos.py', stable, 'netdata/netdata']), \
             patch('urllib.request.urlopen', return_value=response, side_effect=error), \
             contextlib.redirect_stdout(output):
            runpy.run_path(str(SCRIPTS / 'gen-package-repos.py'), run_name='__main__')
        return output.getvalue().strip()

    def test_semver_destinations(self):
        for stable, preview, eligible in (
            ('2.12.1', 'v2.12.2', False),
            ('2.12.2', 'v2.12.2\n', True),
            ('2.12.3', 'v2.12.2', True),
            ('2.9.9', 'v2.12.2', False),
            ('2.12.2', 'v2.9.9', True),
            ('3.0.0', 'v2.99.99', True),
            ('2.12.2', 'v2.12.2-rc.1+build.7', True),
            ('2.12.2', 'v2.12.2+build.7', True),
        ):
            with self.subTest(stable=stable, preview=preview):
                expected = 'netdata/netdata'
                if eligible:
                    expected += ' netdata/netdata-preview'
                self.assertEqual(self.generate(stable, preview), expected)

    def test_missing_preview_is_eligible(self):
        error = HTTPError('https://example.invalid/Version', 404, 'Not Found', None, None)
        self.assertEqual(self.generate('2.12.2', '', error),
                         'netdata/netdata netdata/netdata-preview')

    def test_lookup_failure(self):
        with self.assertRaises(URLError):
            self.generate('2.12.2', 'v2.12.2', error=URLError('offline'))
        with self.assertRaises(ValueError):
            self.generate('2.12.2', 'invalid')

    def test_workflow_channels(self):
        for channel, version, expected in (
            ('release', '2.12.1', 'netdata/netdata'),
            ('release', '2.12.2', 'netdata/netdata netdata/netdata-preview'),
            ('release', '2.12.3', 'netdata/netdata netdata/netdata-preview'),
            ('nightly', 'nightly', 'netdata/netdata-edge'),
            ('devel', '2.12.2', 'netdata/netdata-devel'),
        ):
            script = step('version-check', 'Check Version')['run']
            script = script.replace('${{ github.event_name }}', 'workflow_dispatch')
            script = script.replace('${{ github.event.inputs.type }}', channel)
            script = script.replace('${{ github.event.inputs.version }}', version)
            with self.subTest(channel=channel, version=version), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / 'packaging').mkdir()
                (root / 'packaging/version').write_text('v2.12.2-1-nightly')
                (root / '.github').mkdir()
                (root / '.github/scripts').symlink_to(SCRIPTS, target_is_directory=True)
                preview = root / 'Version'
                preview.write_text('v2.12.2\n')
                # Keep the real workflow command and eligibility logic; redirect only
                # the child Python process's preview lookup to fixed local metadata.
                (root / 'sitecustomize.py').write_text(
                    'from modules import release_versions\n'
                    f'release_versions.PREVIEW_VERSION_URL = {preview.as_uri()!r}\n'
                )
                output = root / 'output'
                subprocess.run(['bash', '-eu', '-c', script], cwd=root, check=True,
                               env={**os.environ, 'GITHUB_OUTPUT': str(output),
                                    'PYTHONPATH': os.pathsep.join((str(root), str(SCRIPTS))),
                                    'REPO_PREFIX': 'netdata/netdata', 'RELEASE_VERSION': version,
                                    'SOURCE_SHA': 'abcdef'})
                result = dict(line.split('=', 1) for line in output.read_text().splitlines())
                self.assertEqual(result['repos'], expected)

    def test_immediate_rpm_uploads_use_both_hosts(self):
        for host in ('packages.netdata.cloud', 'packages2.netdata.cloud'):
            upload = step('build', f'Upload to {host}')
            self.assertIn("matrix.format == 'rpm'", upload['if'])
            self.assertEqual(upload['env']['PACKAGE_REPOS'], '${{ needs.version-check.outputs.repos }}')
            for repos in ('netdata/netdata', 'netdata/netdata netdata/netdata-preview'):
                with self.subTest(host=host, repos=repos):
                    script = upload['run']
                    for key, value in (('repo_distro', 'test/distro'), ('arch', 'amd64'), ('format', 'rpm')):
                        script = script.replace('${{ matrix.' + key + ' }}', value)
                    script = script.replace('.github/scripts/package-upload.sh', 'record_upload')
                    script = 'record_upload() { printf "%s\\n" "$*"; }\n' + script
                    result = subprocess.run(['bash', '-eu', '-c', script], check=True,
                                            capture_output=True, text=True,
                                            env={**os.environ, 'PACKAGE_REPOS': repos})
                    self.assertEqual(result.stdout.splitlines(), [
                        f'{host} test/distro amd64 rpm {repo}' for repo in repos.split()
                    ])

    def test_deb_publisher_receives_only_its_suite_and_selected_repositories(self):
        download = step('publish-debs', 'Download tested DEBs for this suite')
        publish = step('publish-debs', 'Publish tested DEBs')
        publication = WORKFLOW['jobs']['publish-debs']
        self.assertEqual(step('publish-debs', 'Checkout publication helpers')['with']['ref'], '${{ github.sha }}')
        self.assertEqual(step('build', 'Checkout')['with']['ref'], '${{ inputs.source_sha || github.sha }}')
        self.assertEqual(publish['env']['PACKAGE_REPOS'], '${{ needs.version-check.outputs.repos }}')
        self.assertEqual(publication['env']['ARTIFACT_PREFIX'],
                         'tested-deb-${{ matrix.distro }}-${{ matrix.version }}-')
        for repos in ('netdata/netdata', 'netdata/netdata netdata/netdata-preview',
                      'netdata/netdata-edge', 'netdata/netdata-devel'):
            with self.subTest(repos=repos):
                recorder = 'gh() { printf "%s\\n" "$@"; }; python3() { printf "%s\\n" "$@"; }\n'
                result = subprocess.run(
                    ['bash', '-eu', '-c', recorder + download['run'] + publish['run']],
                    check=True, capture_output=True, text=True,
                    env={**os.environ, 'GITHUB_RUN_ID': '12345', 'RUNNER_TEMP': '/tmp/work space',
                         'ARTIFACT_PREFIX': 'tested-deb-debian-13-', 'REPO_DISTRO': 'debian/trixie',
                         'SHARED_DEB_OWNER': 'amd64', 'PACKAGE_REPOS': repos})
                self.assertEqual(result.stdout.splitlines(), [
                    'run', 'download', '12345', '--pattern', 'tested-deb-debian-13-*',
                    '--dir', '/tmp/work space/tested-debs',
                    '.github/scripts/publish-deb.py', '/tmp/work space/tested-debs',
                    'tested-deb-debian-13-', 'debian/trixie', 'amd64', *repos.split(),
                ])

    def test_full_rerun_reuses_the_first_tested_artifact(self):
        lookup = step('build', 'Find original tested DEBs on rerun')
        upload = step('build', 'Save tested and signed DEBs')
        self.assertEqual(lookup['env']['ARTIFACT_NAME'], upload['with']['name'])
        self.assertNotIn('overwrite', upload['with'])
        self.assertIn("github.run_attempt == 1 || steps.original-debs.outputs.count == '0'", upload['if'])
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / 'output'
            for count in ('0', '1'):
                script = 'gh() { echo "$COUNT"; }\n' + lookup['run']
                subprocess.run(['bash', '-eu', '-c', script], check=True,
                               env={**os.environ, 'COUNT': count, 'GITHUB_OUTPUT': str(output),
                                    'GITHUB_REPOSITORY': 'test/packages', 'GITHUB_RUN_ID': '123',
                                    'ARTIFACT_NAME': 'tested-deb-debian-13-amd64'})
            self.assertEqual(output.read_text().splitlines(), ['count=0', 'count=1'])

    def test_only_failed_deb_lanes_save_diagnostics_after_the_publication_artifact(self):
        steps = WORKFLOW['jobs']['build']['steps']
        debug = step('build', 'Save DEBs for debugging')
        upload = step('build', 'Save tested and signed DEBs')
        self.assertGreater(steps.index(debug), steps.index(upload))
        self.assertIn('failure()', debug['if'])
        self.assertIn("steps.build.outcome == 'success'", debug['if'])
        self.assertIn("${{ github.run_attempt }}", debug['with']['name'])
        self.assertTrue(debug['with']['name'].startswith('debug-deb-'))
        self.assertTrue(debug['continue-on-error'])

    def publication_matrix(self, builds):
        matrix_step = step('matrix', 'Read DEB publication matrix')
        self.assertEqual(matrix_step['env']['BUILD_MATRIX'], '${{ steps.set-matrix.outputs.matrix }}')
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / 'output'
            subprocess.run(['bash', '-eu', '-c', matrix_step['run']], check=True,
                           env={**os.environ, 'BUILD_MATRIX': builds, 'GITHUB_OUTPUT': str(output)})
            return json.loads(output.read_text().removeprefix('matrix='))['include']

    def test_deb_publication_matrix_covers_every_active_suite_once(self):
        generator = [sys.executable, str(SCRIPTS / 'gen-matrix-packaging.py')]
        build_matrix = subprocess.check_output([*generator, '0'], cwd=ROOT, text=True)
        builds = json.loads(build_matrix)['include']
        publications = self.publication_matrix(build_matrix)
        expected = {}
        for entry in builds:
            if entry['format'] == 'deb':
                suite = (entry['distro'], entry['version'], entry['repo_distro'])
                expected.setdefault(suite, []).append(entry['arch'])

        actual = [(entry['distro'], entry['version'], entry['repo_distro']) for entry in publications]
        self.assertCountEqual(actual, expected.keys())
        for suite, entry in zip(actual, publications):
            arches = expected[suite]
            self.assertEqual(entry['owner'], 'amd64' if 'amd64' in arches else arches[0])

        # Exercise owner selection if a suite has only non-amd64 lanes.
        yaml = YAML(typ='safe')
        distros = yaml.load(ROOT / '.github/data/distros.yml')
        distro = next(entry for entry in distros['include'] if entry.get('packages', {}).get('type') == 'deb')
        distro['packages']['arches'] = ['arm64', 'armhf']
        distros['include'] = [distro]
        with tempfile.TemporaryDirectory() as directory:
            data = Path(directory) / '.github/data'
            data.mkdir(parents=True)
            yaml.dump(distros, data / 'distros.yml')
            build_matrix = subprocess.check_output([*generator, '0'], cwd=directory, text=True)
            publications = self.publication_matrix(build_matrix)
        self.assertEqual([entry['owner'] for entry in publications], ['armhf'])


if __name__ == '__main__':
    unittest.main()
