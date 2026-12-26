# SPDX-License-Identifier: GPL-3.0-or-later

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import port


class TestPort(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.source = Path(work.name) / "netdata-v2.13.1"
        self.output = Path(work.name) / "overlay"
        self.modules = self.source / "packaging/cmake/Modules"
        self.modules.mkdir(parents=True)
        self.sqlite = self.modules / "NetdataSQLite.cmake"
        # SQLite metadata from the v2.13.1 release, independent of the current source.
        self.digest = "d18fa15aec74d8c17e1463f861095adc01b5ad190256acb4f91d22f0368d232b"
        self.sqlite.write_text(
            'set(SQLITE_VERSION "3.53.4")\n'
            'set(SQLITE_VERSION_NUMBER "3530400")\n'
            'set(SQLITE_VERSION_YEAR "2026")\n'
            f'set(SQLITE_TARBALL_SHA256 "{self.digest}")\n'
        )

    def test_legacy_sources(self):
        (self.modules / "NetdataDlib.cmake").touch()
        for name in ("src/collectors/ioping.plugin/ioping.plugin.in", "src/daemon/anonymous-statistics.sh.in"):
            path = self.source / name
            path.parent.mkdir(parents=True)
            path.touch()
        port.build_port(self.source, self.output, "v2.13.1", "2.13.1_5")
        release = (self.output / "release.mk").read_text()
        self.assertIn("libdlib.so:science/dlib-cpp", release)
        self.assertTrue(list((self.output / "files").glob("patch-*Dlib.cmake")))
        self.assertRegex(release, r"PORTREVISION=\s+5\n")
        plist = (self.output / "pkg-plist").read_text()
        self.assertIn("libexec/netdata/plugins.d/ioping.plugin", plist)
        self.assertIn("lib/netdata/conf.d/ioping.conf.sample", plist)
        self.assertIn("libexec/netdata/plugins.d/anonymous-statistics.sh", plist)

    def test_new_layout_uses_actual_archive_root(self):
        root = self.source.with_name("netdata-v2.13.0-654-g293afea254e")
        self.source.rename(root)
        port.build_port(root, self.output, "v2.13.0-654-nightly", "2.13.0.654")
        release = (self.output / "release.mk").read_text()
        self.assertIn("${WRKDIR}/" + root.name, release)
        self.assertIn("netdata-v2.13.0-654-nightly", release)
        self.assertNotIn("libdlib", release)
        self.assertFalse(list((self.output / "files").glob("patch-*Dlib.cmake")))
        plist = (self.output / "pkg-plist").read_text()
        self.assertNotIn("ioping.plugin", plist)
        self.assertNotIn("anonymous-statistics.sh", plist)

    def test_checkout_sqlite(self):
        checkout = Path(__file__).resolve().parents[3]
        self.sqlite.write_bytes((checkout / "packaging/cmake/Modules/NetdataSQLite.cmake").read_bytes())
        year, filename, digest = port.build_port(self.source, self.output, "v2.13.1", "2.13.1")
        release = (self.output / "release.mk").read_text()
        number = filename.removeprefix("sqlite-src-").removesuffix(".zip")
        self.assertIn(f"SQLITE_VERSION_NUMBER=\t{number}\n", release)
        for value in (number, year, digest):
            self.assertIn(f'"{value}"', self.sqlite.read_text())

    def test_port_cli_uses_release_year_and_fixed_overlay(self):
        self.sqlite.write_text(self.sqlite.read_text().replace("2026", "2027"))
        overlay = self.source.parent / "input/overlay/net-mgmt/netdata"
        overlay.parent.mkdir(parents=True)
        result = subprocess.check_output(
            [sys.executable, "-B", port.__file__, self.source, "v2.13.1", "2.13.1_5"],
            cwd=self.source.parent, text=True,
        )
        self.assertEqual(result.split(), ["2027", "sqlite-src-3530400.zip", self.digest])
        self.assertIn("SQLITE_VERSION_NUMBER=\t3530400\n", (overlay / "release.mk").read_text())

    def test_rejects_invalid_sqlite_before_writing(self):
        original = self.sqlite.read_text()
        for index, bad in enumerate((
            original.replace("2026", "20２6"), original.replace("2026", "2026/.."),
            original.replace("3530400", "3540100"), original.replace("3530400", "353040０"),
            original.replace("3530400", "$(CMD)"), original.replace(self.digest, "0" * 64),
            original.replace(self.digest, "a" * 63), original.replace("SQLITE_VERSION_YEAR", "OTHER"),
            original + 'set("SQLITE_TARBALL_SHA256" "' + "f" * 64 + '")\n',
            original + 'set([=[SQLITE_VERSION_YEAR]=] "2027")\n',
            original + original, original + 'set(SQLITE_TARBALL_SHA256 "${other}")\n',
        )):
            with self.subTest(bad=bad):
                output = self.output.with_name(f"bad-{index}")
                self.sqlite.write_text(bad)
                with self.assertRaisesRegex(ValueError, "SQLite"):
                    port.build_port(self.source, output, "v2.13.1", "2.13.1_5")
                self.assertFalse(output.exists())
