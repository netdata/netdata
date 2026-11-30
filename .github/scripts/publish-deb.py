#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Publish one suite's tested DEBs after APT can fetch its shared dependencies."""

import argparse
import concurrent.futures
from dataclasses import dataclass
import hashlib
from http.client import IncompleteRead
import os
import re
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time
from urllib.error import HTTPError
from urllib.parse import quote, unquote
from urllib.request import Request, urlopen


CHANNELS = {
    "netdata/netdata": "stable",
    "netdata/netdata-edge": "edge",
    "netdata/netdata-preview": "preview",
    "netdata/netdata-devel": "devel",
}
PRIMARY = "packages.netdata.cloud"
SECONDARY = "packages2.netdata.cloud"
SCRIPTS = Path(__file__).resolve().parent


@dataclass
class SharedPackage:
    file: Path
    version: str
    sha256: str


@dataclass
class Packages:
    shared: list[SharedPackage]
    native: list[Path]


def control(file, field):
    return subprocess.check_output(["dpkg-deb", "-f", file, field], text=True).strip()


def load_packages(artifacts, owner, artifact_prefix):
    owner_dir = artifacts / (artifact_prefix + owner)
    if not owner_dir.is_dir():
        raise RuntimeError(f"Missing tested publisher artifact {owner_dir.name}")

    manifest = {}
    for line in (owner_dir / "shared.sha256").read_text().splitlines():
        checksum, name = line.split("  ", 1)
        if not re.fullmatch(r"[0-9a-f]{64}", checksum) or name in manifest:
            raise RuntimeError(f"Invalid shared checksum entry for {name}")
        manifest[name] = checksum
    shared = []
    for file in sorted(owner_dir.glob("*_all.deb")):
        if control(file, "Architecture") != "all":
            raise RuntimeError(f"Invalid architecture-independent package {file.name}")
        with file.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        if digest != manifest.get(file.name):
            raise RuntimeError(f"Artifact checksum mismatch for {file.name}")
        shared.append(SharedPackage(file, control(file, "Version"), digest))
    names = {package.file.name for package in shared}
    if not names or names != manifest.keys():
        raise RuntimeError(f"Incomplete shared package inventory in {owner_dir.name}")

    native = []
    agent_version = None
    for lane in sorted(artifacts.glob(artifact_prefix + "*")):
        arch = lane.name[len(artifact_prefix):]
        if {p.name for p in lane.glob("*_all.deb")} != names:
            raise RuntimeError(f"Shared package inventory differs in {lane.name}")
        files = sorted(lane.glob(f"*_{arch}.deb"))
        agents = list(lane.glob(f"netdata_*_{arch}.deb"))
        if len(agents) != 1 or len(files) + len(names) != len(list(lane.glob("*.deb"))):
            raise RuntimeError(f"Invalid architecture-specific package inventory in {lane.name}")
        version = control(agents[0], "Version")
        if control(agents[0], "Architecture") != arch or (agent_version and version != agent_version):
            raise RuntimeError(f"Agent architecture or release version differs in {lane.name}")
        agent_version = version
        native.extend(files)
    return Packages(shared, native)


def public_file(url):
    # Use the same spelling of escaped '+' and client family as APT.
    request = Request(url, headers={"User-Agent": "Debian APT-HTTP/1.3"})
    try:
        with urlopen(request, timeout=20) as response:
            return response.read()
    except HTTPError as error:
        if error.code == 404:
            return None
        raise


class AptRepository:
    def __init__(self, root, base_url, suite, keyring):
        self.root = root
        self.base = base_url.rstrip("/") + "/"
        self.suite = suite
        empty = root / "empty"
        empty.mkdir()
        (root / "lists/partial").mkdir(parents=True)
        (root / "sources.list").write_text(f"deb [signed-by={keyring}] {self.base} {suite}/\n")
        config = root / "apt.conf"
        config.write_text(f'''Dir::Etc::Parts "{empty}";
Dir::Etc::main "/dev/null";
Dir::Etc::sourcelist "{root}/sources.list";
Dir::Etc::sourceparts "{empty}";
Dir::State::lists "{root}/lists";
Dir::State::status "/dev/null";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Acquire::Languages "none";
Acquire::http::Timeout "20";
Acquire::https::Timeout "20";
APT::Update::Error-Mode "any";
''')
        self.env = {**os.environ, "APT_CONFIG": str(config), "LC_ALL": "C"}

    def apt(self, *args):
        return subprocess.run(["apt-get", *args], env=self.env, cwd=self.root,
                              capture_output=True, text=True, timeout=90)

    def refresh(self):
        result = self.apt("update")
        if result.returncode == 0:
            return True
        # A new, empty suite gets its first signed index after the first upload.
        suite_url = self.base + self.suite + "/"
        if public_file(suite_url + "InRelease") is None and public_file(suite_url + "Release") is None:
            return False
        raise OSError(f"apt-get update: {result.stderr.strip()}")

    def indexed(self, package):
        name = package.file.name.split("_", 1)[0]
        result = self.apt("--print-uris", "download", f"{name}={package.version}")
        if result.returncode:
            if "was not found" in result.stderr or "Unable to locate package" in result.stderr:
                return None
            raise OSError(f"apt-get download: {result.stderr.strip()}")
        uri, _, size, digest = shlex.split(result.stdout)
        if unquote(uri) != self.base + self.suite + "/" + package.file.name or not digest.startswith("SHA256:"):
            raise RuntimeError(f"Unexpected APT record for {package.file.name}: {result.stdout.strip()}")
        return uri, int(size), digest.removeprefix("SHA256:")


def wait_for_shared(packages, repo, suite, base_url, keyring, submit, timeout, interval, reserve=None):
    destination = f"{base_url.rstrip('/')}/{suite}/"
    deadline = time.monotonic() + timeout
    submitted = set()
    with tempfile.TemporaryDirectory() as temp:
        apt = AptRepository(Path(temp), base_url, suite, keyring)
        while True:
            missing = []
            waiting = []
            try:
                has_index = apt.refresh()
                for package in packages.shared:
                    name = package.file.name
                    record = apt.indexed(package) if has_index else None
                    if record and record[2] != package.sha256:
                        raise RuntimeError(f"{destination}{name}: indexed SHA256 {record[2]} conflicts with the build")
                    url = record[0] if record else destination + quote(name).replace("%2B", "%2b")
                    data = public_file(url)
                    digest = hashlib.sha256(data).hexdigest() if data is not None else None
                    if digest is not None and digest != package.sha256:
                        raise RuntimeError(f"{url}: served SHA256 {digest} conflicts with the build")
                    if not (record and data is not None and (len(data), digest) == record[1:]):
                        waiting.append(name)
                        if data is None and name not in submitted:
                            missing.append(package.file)
                status = ", ".join(waiting)
            except (OSError, IncompleteRead, subprocess.TimeoutExpired) as error:
                # A failed read proves neither absence nor readiness.
                missing = []
                status = str(error)
            else:
                if reserve is not None:
                    reserve()
                    reserve = None
            if missing and submit:
                submit(missing, True)
                submitted.update(p.name for p in missing)
            if not status:
                return
            print(f"Waiting for {repo} at {destination}: {status}", flush=True)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RuntimeError(f"Timed out waiting for verified shared packages at {destination}: {status}")
            time.sleep(min(interval, remaining))


def publish_destination(packages, repo, distro, base_url, keyring, upload, *, timeout=1800, interval=30,
                        client_base=None, reserve=None):
    suite = distro.split("/")[1]
    wait_for_shared(packages, repo, suite, base_url, keyring, upload, timeout, interval, reserve)
    if client_base:
        wait_for_shared(packages, repo, suite, client_base, keyring, None, timeout, interval)
    upload(packages.native, False)


def host_receipts(host, distro, shared, *, verify_only=False):
    # Stable and preview may receive the same filename. Its identity is shared across channels.
    directory = f"/home/netdatabot/package-receipts/{distro}"
    args = ["sh", "-s", "--", directory]
    if verify_only:
        args.append("--verify")
    for package in shared:
        args.extend([package.sha256, package.file.name])
    cmd = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", f"netdatabot@{host}", shlex.join(args)]
    action = "Verifying" if verify_only else "Reserving"
    print(f"{action} shared package checksums at {host}:{directory}", flush=True)
    with (SCRIPTS / "reserve-deb-checksums.sh").open("rb") as script:
        subprocess.run(cmd, stdin=script, check=True)


def publish_host(packages, host, repo, distro, keyring):
    family, _ = distro.split("/")
    base = f"https://{host}/repos/{CHANNELS[repo]}/{family}/"

    def upload(files, shared):
        subprocess.run([SCRIPTS / "package-upload.sh", host, distro, "-", "deb", repo,
                        "--new-files" if shared else "--files", *files], check=True)

    def reserve():
        try:
            host_receipts(SECONDARY, distro, packages.shared)
        except subprocess.CalledProcessError as error:
            if host != PRIMARY or error.returncode != 255:
                raise
            # A primary receipt is created only after the authority accepts these same bytes.
            print(f"{SECONDARY} SSH unavailable. Checking previously approved receipts on {PRIMARY}.", flush=True)
            host_receipts(PRIMARY, distro, packages.shared, verify_only=True)
            return
        if host == PRIMARY:
            host_receipts(PRIMARY, distro, packages.shared)

    client = f"http://repository.netdata.cloud/repos/{CHANNELS[repo]}/{family}/"
    publish_destination(packages, repo, distro, base, keyring, upload, client_base=client, reserve=reserve)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("artifacts", type=Path)
    parser.add_argument("artifact_prefix")
    parser.add_argument("distro")
    parser.add_argument("owner")
    parser.add_argument("repos", nargs="+", choices=CHANNELS)
    args = parser.parse_args()
    packages = load_packages(args.artifacts, args.owner, args.artifact_prefix)
    with tempfile.TemporaryDirectory() as temp:
        keyring = Path(temp) / "netdata.asc"
        key = public_file("https://repository.netdata.cloud/netdatabot.gpg.key")
        if not key:
            raise RuntimeError("Netdata archive signing key is unavailable")
        keyring.write_bytes(key)
        failed = False
        with concurrent.futures.ThreadPoolExecutor() as pool:
            jobs = {pool.submit(publish_host, packages, host, repo, args.distro, keyring): (host, repo)
                    for host in (PRIMARY, SECONDARY) for repo in args.repos}
            for job in concurrent.futures.as_completed(jobs):
                host, repo = jobs[job]
                try:
                    job.result()
                except Exception as error:
                    # Preserve the release workflow's best-effort primary upload policy.
                    level = "warning" if host == PRIMARY else "error"
                    print(f"::{level}::{host} {repo} {args.distro}: {error}", file=sys.stderr)
                    failed |= host == SECONDARY
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
