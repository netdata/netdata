# SPDX-License-Identifier: GPL-3.0-or-later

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
        self.sqlite.write_text(
            f'set(SQLITE_VERSION_NUMBER "{port.SQLITE_VERSION}")\n'
            f'set(SQLITE_TARBALL_SHA256 "{port.SQLITE_SHA256}")\n'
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

    def test_rejects_sqlite_drift_before_writing(self):
        original = self.sqlite.read_text()
        for value in (port.SQLITE_VERSION, port.SQLITE_SHA256):
            with self.subTest(value=value):
                self.sqlite.write_text(original.replace(value, "0" * len(value)))
                with self.assertRaisesRegex(ValueError, "SQLite"):
                    port.build_port(self.source, self.output, "v2.13.1", "2.13.1_5")
                self.assertFalse(self.output.exists())
