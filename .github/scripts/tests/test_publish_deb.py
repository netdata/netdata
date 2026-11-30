# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise DEB publication against a signed flat APT repository."""
from email.utils import formatdate
from functools import partial
from hashlib import sha256
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path
from posixpath import normpath
from urllib.parse import unquote, urlsplit
from unittest.mock import patch
import os
import shlex
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest


ARTIFACT_PREFIX = 'tested-deb-debian-13-'
ARCHITECTURES = ('amd64', 'arm64', 'armhf')
OWNER = 'amd64'
SHARED_PACKAGES = ('netdata-plugin-chartsd', 'netdata-plugin-pythond')
VERSION = '2.99.0+debian13'
REPO = 'netdata/netdata-edge'
DISTRO = 'debian/trixie'
SUITE = 'trixie'
WEB_SUITE = f'repos/edge/debian/{SUITE}'

LOADER = SourceFileLoader('publish_deb', str(Path(__file__).resolve().parents[1] / 'publish-deb.py'))
SPEC = spec_from_loader(LOADER.name, LOADER)
PUBLISHER = module_from_spec(SPEC)
sys.modules[SPEC.name] = PUBLISHER
LOADER.exec_module(PUBLISHER)


def digest(path):
    return sha256(path.read_bytes()).hexdigest()


def write_index(suite, index):
    # Give successive publications distinct HTTP Last-Modified seconds.
    in_release = suite / 'InRelease'
    timestamp = int(in_release.stat().st_mtime) + 1 if in_release.exists() else int(time.time()) - 60
    for name, contents in index.items():
        path = suite / name
        path.write_bytes(contents)
        os.utime(path, (timestamp, timestamp))


class RepositoryHandler(SimpleHTTPRequestHandler):
    def do_GET(self):
        path = normpath(unquote(urlsplit(self.path).path))
        with self.server.index_lock:
            if path == f'/{WEB_SUITE}/InRelease' and self.server.pending_index:
                if self.server.served_stale_index:
                    write_index(Path(self.directory) / WEB_SUITE, self.server.pending_index)
                    self.server.pending_index = None
                else:
                    self.server.served_stale_index = True
        super().do_GET()

    def copyfile(self, source, outputfile):
        if normpath(unquote(urlsplit(self.path).path)) == self.server.truncate_once:
            # SimpleHTTPRequestHandler has already sent the real Content-Length.
            self.server.truncate_once = None
            outputfile.write(source.read(1))
            self.close_connection = True
            return
        super().copyfile(source, outputfile)

    def send_response(self, code, message=None):
        path = normpath(unquote(urlsplit(self.path).path))
        if code == 200 and path.endswith('.deb'):
            with self.server.index_lock:
                if self.server.pending_index is None:
                    self.server.downloads.add(path)
        super().send_response(code, message)

    def log_message(self, *args):
        pass


@unittest.skipUnless(
    all(shutil.which(tool) for tool in ('apt-get', 'ar', 'dpkg-deb', 'gpg', 'gpgconf')),
    'requires APT and Debian package and signing tools',
)
class PublishDebTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temporary = tempfile.TemporaryDirectory(prefix='publish-deb-key-')
        cls.addClassCleanup(temporary.cleanup)
        cls.signing_home = Path(temporary.name) / 'gnupg'
        cls.signing_home.mkdir(mode=0o700)
        cls.addClassCleanup(
            subprocess.run,
            ['gpgconf', '--homedir', str(cls.signing_home), '--kill', 'gpg-agent'],
            check=True, capture_output=True,
        )
        cls.gpg('--quick-generate-key', 'APT Fixture <apt@example.invalid>', 'rsa3072', 'sign', '0')
        cls.keyring = Path(temporary.name) / 'fixture.asc'
        cls.keyring.write_bytes(cls.gpg('--armor', '--export'))

    @classmethod
    def gpg(cls, *args, input=None):
        return subprocess.run(
            ['gpg', '--homedir', str(cls.signing_home), '--batch', '--pinentry-mode', 'loopback',
             '--passphrase', '', *args],
            input=input, check=True, capture_output=True,
        ).stdout

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='publish-deb-repo-')
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.artifacts = self.root / 'artifacts'
        self.webroot = self.root / 'public'
        self.suite = self.webroot / WEB_SUITE
        self.suite.mkdir(parents=True)
        self.uploads = []
        self.shared = []
        self.unsigned = []
        self.native = []
        self.build_artifacts()

        handler = partial(RepositoryHandler, directory=str(self.webroot))
        self.server = ThreadingHTTPServer(('127.0.0.1', 0), handler)
        self.server.index_lock = threading.Lock()
        self.server.downloads = set()
        self.server.truncate_once = None
        self.server.pending_index = None
        self.server.served_stale_index = False
        self.addCleanup(self.server.server_close)
        thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(self.server.shutdown)
        self.base_url = f'http://127.0.0.1:{self.server.server_port}/repos/edge/debian/'

    def build_artifacts(self):
        for arch in ARCHITECTURES:
            lane = self.artifacts / f'{ARTIFACT_PREFIX}{arch}'
            lane.mkdir(parents=True)
            self.native.append(self.build_deb(lane, 'netdata', arch, arch))
            manifest = []
            for name in SHARED_PACKAGES:
                package = self.build_deb(lane, name, 'all', arch)
                if arch == OWNER:
                    unsigned = self.root / 'unsigned' / package.name
                    unsigned.parent.mkdir(exist_ok=True)
                    self.unsigned.append(Path(shutil.copyfile(package, unsigned)))
                    self.shared.append(package)
                self.append_signature_member(package, arch)
                manifest.append(f'{digest(package)}  {package.name}\n')
            (lane / 'shared.sha256').write_text(''.join(manifest))

    def build_deb(self, output, name, arch, payload):
        with tempfile.TemporaryDirectory(dir=self.root) as temporary:
            tree = Path(temporary)
            (tree / 'DEBIAN').mkdir()
            control = (
                f'Package: {name}\nVersion: {VERSION}\nArchitecture: {arch}\n'
                'Maintainer: APT Fixture <apt@example.invalid>\nDescription: APT publication fixture\n'
            )
            if name == 'netdata':
                dependencies = ', '.join(f'{dependency} (= {VERSION})' for dependency in SHARED_PACKAGES)
                control += f'Depends: {dependencies}\n'
            (tree / 'DEBIAN/control').write_text(control)
            data = tree / 'usr/share' / name
            data.mkdir(parents=True)
            (data / 'payload').write_text(payload)
            package = output / f'{name}_{VERSION}_{arch}.deb'
            subprocess.run(['dpkg-deb', '--root-owner-group', '--build', str(tree), str(package)],
                           check=True, capture_output=True)
        return package

    def append_signature_member(self, package, contents):
        # Produce different archive bytes without changing the package metadata or payload.
        member = self.root / '_gpgorigin'
        member.write_text(contents)
        subprocess.run(['ar', 'q', str(package), str(member)], check=True, capture_output=True)

    def build_index(self, files):
        packages = b''
        for path in files:
            control = subprocess.run(
                ['dpkg-deb', '--field', str(path)], check=True, capture_output=True,
            ).stdout
            record = f'Filename: {SUITE}/{path.name}\nSize: {path.stat().st_size}\nSHA256: {digest(path)}\n'
            packages += control.rstrip(b'\n') + b'\n' + record.encode() + b'\n'
        release = (
            'Origin: APT Fixture\nLabel: APT Fixture\nSuite: trixie\nCodename: trixie\n'
            f'Date: {formatdate(usegmt=True)}\nArchitectures: all {" ".join(ARCHITECTURES)}\n'
            f'SHA256:\n {sha256(packages).hexdigest()} {len(packages)} Packages\n'
        )
        in_release = self.gpg('--clearsign', input=release.encode())
        return {'Packages': packages, 'InRelease': in_release}

    def publish_index(self, files):
        write_index(self.suite, self.build_index(files))

    def upload(self, files, shared):
        self.uploads.append((shared, set(files)))
        return [Path(shutil.copyfile(path, self.suite / path.name)) for path in files]

    def inventory(self):
        return PUBLISHER.load_packages(self.artifacts, OWNER, ARTIFACT_PREFIX)

    def publish(self, *, upload=None, timeout=6):
        return PUBLISHER.publish_destination(
            self.inventory(), REPO, DISTRO, self.base_url, self.keyring,
            upload or self.upload, timeout=timeout, interval=0.05,
        )

    def assert_downloaded_shared(self):
        for path in self.shared:
            self.assertIn(f'/{WEB_SUITE}/{path.name}', self.server.downloads)

    def test_delayed_index_withholds_all_native_packages_and_retry_skips_shared(self):
        # Initially the suite is unindexed. Ingestion creates an index only after
        # APT has checked at least once following the shared upload.
        def upload(files, shared):
            staged = self.upload(files, shared)
            if shared:
                with self.server.index_lock:
                    self.server.pending_index = self.build_index(staged)
            else:
                self.assert_downloaded_shared()

        self.publish(upload=upload)
        self.assertTrue(self.server.served_stale_index)
        self.assertIsNone(self.server.pending_index)
        self.assertEqual(self.uploads, [(True, set(self.shared)), (False, set(self.native))])

        self.uploads.clear()
        self.server.downloads.clear()
        self.publish(upload=upload)
        self.assertEqual(self.uploads, [(False, set(self.native))])

    def test_pre_signing_owner_bytes_are_a_conflict(self):
        for path in self.unsigned:
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index(self.unsigned)

        with self.assertRaisesRegex(RuntimeError, 'indexed SHA256.*conflicts'):
            self.publish()
        self.assertEqual(self.uploads, [])

    def test_partial_retry_uploads_only_the_missing_shared_package(self):
        existing, missing = self.shared
        shutil.copyfile(existing, self.suite / existing.name)
        self.publish_index((existing,))

        def upload(files, shared):
            staged = self.upload(files, shared)
            if shared:
                self.publish_index((existing, *staged))
            else:
                self.assert_downloaded_shared()

        self.publish(upload=upload)
        self.assertEqual(self.uploads, [(True, {missing}), (False, set(self.native))])

    def test_retry_restores_only_the_indexed_file_returning_404(self):
        existing, missing = self.shared
        shutil.copyfile(existing, self.suite / existing.name)
        self.publish_index(self.shared)
        events = []

        def upload(files, shared):
            events.append('shared' if shared else 'native')
            if not shared:
                self.assert_downloaded_shared()
            self.upload(files, shared)

        PUBLISHER.publish_destination(self.inventory(), REPO, DISTRO, self.base_url, self.keyring,
                                      upload, reserve=lambda: events.append('reserve'), timeout=2, interval=0.05)
        self.assertEqual(events, ['reserve', 'shared', 'native'])
        self.assertEqual(self.uploads, [(True, {missing}), (False, set(self.native))])

    def test_transient_truncated_download_recovers_without_a_shared_upload(self):
        for path in self.shared:
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index(self.shared)
        self.server.truncate_once = f'/{WEB_SUITE}/{self.shared[0].name}'

        self.publish()
        self.assertIsNone(self.server.truncate_once)
        self.assertEqual(self.uploads, [(False, set(self.native))])

    def test_existing_conflicting_shared_bytes_prevent_any_upload(self):
        conflict = self.artifacts / f'{ARTIFACT_PREFIX}arm64' / self.shared[0].name
        for path in (conflict, self.shared[1]):
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index((conflict, self.shared[1]))

        with self.assertRaisesRegex(RuntimeError, 'indexed SHA256.*conflicts'):
            self.publish()
        self.assertEqual(self.uploads, [])

    def test_conflicting_download_withholds_native_packages(self):
        for path in self.shared:
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index(self.shared)
        changed = self.artifacts / f'{ARTIFACT_PREFIX}arm64' / self.shared[0].name
        shutil.copyfile(changed, self.suite / changed.name)

        with self.assertRaisesRegex(RuntimeError, 'served SHA256.*conflicts'):
            self.publish()
        self.assertIn(f'/{WEB_SUITE}/{changed.name}', self.server.downloads)
        self.assertEqual(self.uploads, [])

    def test_pre_signing_download_must_match_the_signed_index(self):
        for path in self.unsigned:
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index(self.shared)

        with self.assertRaisesRegex(RuntimeError, 'served SHA256.*conflicts'):
            self.publish(timeout=1)
        self.assertIn(f'/{WEB_SUITE}/{self.shared[0].name}', self.server.downloads)
        self.assertEqual(self.uploads, [])

    def test_invalid_index_signature_prevents_any_upload(self):
        index = self.build_index(self.shared)
        index['InRelease'] = index['InRelease'].replace(b'Origin: APT Fixture', b'Origin: Altered')
        write_index(self.suite, index)

        with self.assertRaisesRegex(RuntimeError, 'Timed out waiting.*apt-get update') as error:
            self.publish(timeout=1)
        self.assertRegex(str(error.exception), 'BADSIG|[Ss]ignature')
        self.assertEqual(self.uploads, [])

    def test_unsigned_release_is_not_an_empty_suite(self):
        (self.suite / 'Release').write_text('Origin: Untrusted fixture\n')
        with self.assertRaisesRegex(RuntimeError, 'Timed out waiting.*apt-get update'):
            self.publish(timeout=1)
        self.assertEqual(self.uploads, [])

    def test_ingestion_timeout_withholds_native_packages(self):
        with self.assertRaisesRegex(RuntimeError, 'Timed out waiting'):
            self.publish(timeout=1)
        self.assertEqual(self.uploads, [(True, set(self.shared))])

    def test_failed_shared_upload_withholds_native_packages(self):
        def fail_upload(files, shared):
            self.uploads.append((shared, set(files)))
            raise OSError('fixture upload failure')

        with self.assertRaisesRegex(OSError, 'fixture upload failure'):
            self.publish(upload=fail_upload)
        self.assertEqual(self.uploads, [(True, set(self.shared))])

    def test_unindexed_conflicting_retry_fails_before_upload(self):
        receipts = self.root / 'receipts'
        packages = self.inventory()
        helper = Path(PUBLISHER.__file__).with_name('reserve-deb-checksums.sh')

        def claim(*args):
            subprocess.run(['sh', helper, receipts, *args], check=True, capture_output=True)

        # Model a different signed file already accepted into the same host's inbox.
        pending = self.artifacts / f'{ARTIFACT_PREFIX}arm64' / self.shared[0].name
        claim(digest(pending), pending.name)

        def reserve():
            claim(*(value for pkg in packages.shared for value in (pkg.sha256, pkg.file.name)))

        with self.assertRaises(subprocess.CalledProcessError):
            PUBLISHER.publish_destination(packages, REPO, DISTRO, self.base_url, self.keyring,
                                          self.upload, reserve=reserve, timeout=1, interval=0.05)
        self.assertEqual(self.uploads, [])
        self.assertEqual((receipts / (pending.name + '.sha256')).read_text().strip(), digest(pending))

    def publish_to_fixture_host(self, packages, host, repo=REPO, *, offline=None, ingest=True):
        # Map the real SSH command to this host's private directory. Keep the receipt shell,
        # APT reads and public downloads real, and simulate the repository worker at upload.
        real_run = subprocess.run
        publish_destination = PUBLISHER.publish_destination

        def run(cmd, **kwargs):
            if cmd[0] == 'ssh':
                remote_host = cmd[-2].removeprefix('netdatabot@')
                if remote_host == offline:
                    raise subprocess.CalledProcessError(255, cmd)
                shell = shlex.split(cmd[-1])
                directory = shell.index('--') + 1
                relative = Path(shell[directory]).relative_to('/home/netdatabot/package-receipts')
                shell[directory] = str(self.root / 'receipts' / remote_host / relative)
                return real_run(shell, **kwargs)
            if cmd[0] == PUBLISHER.SCRIPTS / 'package-upload.sh':
                self.assertEqual(cmd[1], host)
                self.assertEqual(cmd[5], repo)
                self.uploads.append((host, cmd[6]))
                if cmd[6] == '--new-files' and ingest:
                    target = self.webroot / host / PUBLISHER.CHANNELS[repo] / SUITE
                    target.mkdir(parents=True, exist_ok=True)
                    for path in cmd[7:]:
                        shutil.copyfile(path, target / path.name)
                    write_index(target, self.build_index(cmd[7:]))
                return subprocess.CompletedProcess(cmd, 0)
            return real_run(cmd, **kwargs)

        def local_destination(packages, repo, distro, base, keyring, upload, **kwargs):
            local = f'http://127.0.0.1:{self.server.server_port}/{host}/{PUBLISHER.CHANNELS[repo]}/'
            return publish_destination(packages, repo, distro, local, keyring, upload,
                                       timeout=5 if ingest else 0, interval=0.05,
                                       reserve=kwargs['reserve'], client_base=local)

        with patch.object(subprocess, 'run', run), patch.object(PUBLISHER, 'publish_destination', local_destination):
            PUBLISHER.publish_host(packages, host, repo, DISTRO, self.keyring)

    def test_authority_binds_both_hosts_and_channels_before_indexing(self):
        primary, authority = PUBLISHER.PRIMARY, PUBLISHER.SECONDARY
        original = self.inventory()
        rebuild = PUBLISHER.load_packages(self.artifacts, 'arm64', ARTIFACT_PREFIX)
        with self.assertRaisesRegex(RuntimeError, 'Timed out waiting'):
            self.publish_to_fixture_host(original, primary, 'netdata/netdata', ingest=False)
        self.assertEqual(self.uploads, [(primary, '--new-files')])
        self.uploads.clear()

        with self.assertRaises(subprocess.CalledProcessError):
            self.publish_to_fixture_host(rebuild, authority, 'netdata/netdata-preview')
        self.assertEqual(self.uploads, [])
        self.publish_to_fixture_host(original, authority, 'netdata/netdata-preview')
        self.assertEqual(self.uploads, [(authority, '--new-files'), (authority, '--files')])

    def test_authority_outage_withholds_first_upload_and_allows_exact_primary_retry(self):
        primary, authority = PUBLISHER.PRIMARY, PUBLISHER.SECONDARY
        original = self.inventory()
        with self.assertRaises(subprocess.CalledProcessError):
            self.publish_to_fixture_host(original, primary, offline=authority)
        self.assertEqual(self.uploads, [])
        self.assertFalse((self.root / 'receipts').exists())

        with self.assertRaisesRegex(RuntimeError, 'Timed out waiting'):
            self.publish_to_fixture_host(original, primary, ingest=False)
        self.uploads.clear()
        rebuild = PUBLISHER.load_packages(self.artifacts, 'arm64', ARTIFACT_PREFIX)
        with self.assertRaises(subprocess.CalledProcessError):
            self.publish_to_fixture_host(rebuild, primary, offline=authority)
        self.assertEqual(self.uploads, [])
        self.publish_to_fixture_host(original, primary, offline=authority)
        self.assertEqual(self.uploads, [(primary, '--new-files'), (primary, '--files')])

    def test_client_route_must_be_ready_after_the_host_is_ready(self):
        for path in self.shared:
            shutil.copyfile(path, self.suite / path.name)
        self.publish_index(self.shared)
        # The same HTTP server serves an empty client-facing mirror under another path.
        client_base = self.base_url.replace("/repos/edge/", "/public/edge/")
        with self.assertRaisesRegex(RuntimeError, "Timed out waiting"):
            PUBLISHER.publish_destination(self.inventory(), REPO, DISTRO, self.base_url,
                                          self.keyring, self.upload, client_base=client_base,
                                          timeout=1, interval=0.05)
        self.assertEqual(self.uploads, [])
        self.assert_downloaded_shared()

    def test_missing_owner_is_rejected(self):
        owner_lane = self.artifacts / f'{ARTIFACT_PREFIX}{OWNER}'
        owner_lane.rename(self.root / 'missing-owner')
        with self.assertRaises(RuntimeError):
            self.inventory()

    def test_missing_owner_shared_package_is_rejected(self):
        self.shared[0].unlink()
        with self.assertRaises(RuntimeError):
            self.inventory()


if __name__ == '__main__':
    unittest.main()
