#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise source installation and build selection without downloading a JDK."""

from pathlib import Path
import platform
import re
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGINS = Path('usr/libexec/netdata/plugins.d')
DATA = Path('usr/share/netdata/java')
PLUGIN_CONFIG = Path('usr/lib/netdata/conf.d/java.conf')
JOB_CONFIG = Path('usr/lib/netdata/conf.d/java/java.conf')
RULE_CONFIG = Path('usr/lib/netdata/conf.d/java/sd/jvm.conf')
NATIVE = (platform.system() == 'Linux' and platform.machine() == 'x86_64'
          and platform.libc_ver()[0] == 'glibc')


class JavaInstallerTests(unittest.TestCase):
    def test_feature_selection(self):
        installer = (ROOT / 'netdata-installer.sh').read_text()
        start = installer.index('DONOTSTART=0')
        end = installer.index('\ndone', installer.index('while [ -n "${1}" ]; do', start)) + len('\ndone')
        script = '. packaging/installer/functions.sh\n' + installer[start:end] + r'''
check_for_module() { return 1; }
prepare_cmake_options
printf '%s\n' "$NETDATA_CMAKE_OPTIONS"
'''
        for options, enabled in (
                ([], False),
                (['--enable-plugin-java'], True),
                (['--enable-plugin-java', '--disable-plugin-java'], False),
                (['--enable-plugin-java', '--disable-go'], False),
                (['--disable-go', '--enable-plugin-java'], True)):
            with self.subTest(options=options):
                result = subprocess.run(['bash', '-c', script, 'test', *options], cwd=ROOT,
                                        capture_output=True, text=True, check=True)
                self.assertIn('-DENABLE_PLUGIN_JAVA=' + ('On' if enabled else 'Off'), result.stdout.split())


    def test_source_installer_grants_reserved_port(self):
        installer = (ROOT / 'netdata-installer.sh').read_text()
        begin = installer.index('  if [ "${ENABLE_JAVA}" -eq 1 ]; then', installer.index('admin_group='))
        end = installer.index('\n  fi\n', begin) + len('\n  fi\n')
        prefix = ('run() { printf "%s\\n" "$*"; [ "$1" != setcap ] || [ -z "$TEST_SETCAP_FAIL" ]; }\n'
                  'warning() { printf "warning\\n"; }\nNETDATA_PREFIX=/prefix\n')
        plugins = f'/prefix/{PLUGINS}'
        commands = [f'chmod 0755 {plugins}/nd-java-monitor',
                    f'setcap cap_net_bind_service=p {plugins}/java.plugin']
        for name, environment, expected in (
                ('enabled', {'ENABLE_JAVA': '1'}, commands),
                ('setcap fails', {'ENABLE_JAVA': '1', 'TEST_SETCAP_FAIL': '1'}, [*commands, 'warning']),
                ('disabled', {'ENABLE_JAVA': '0'}, [])):
            with self.subTest(case=name):
                result = subprocess.run(['/bin/sh', '-c', prefix + installer[begin:end]],
                                        capture_output=True, text=True, env=environment)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines(), expected)


@unittest.skipUnless(shutil.which('cmake'), 'CMake is required')
class JavaDeliveryTests(unittest.TestCase):
    def configure(self, *options, reject=False):
        temporary = tempfile.TemporaryDirectory(prefix='netdata-java-delivery-')
        self.addCleanup(temporary.cleanup)
        source = Path(temporary.name)
        for name in ('src', 'packaging', 'LICENSE', 'README.md'):
            (source / name).symlink_to(ROOT / name)
        (source / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.16...3.30)
project(JavaDelivery VERSION 1.2.3 LANGUAGES C)
list(APPEND CMAKE_MODULE_PATH "''' + str(MODULES) + '''")
set(NETDATA_PACKAGE_VERSION 1.2.3)
set(NETDATA_RUNTIME_PREFIX "${CMAKE_INSTALL_PREFIX}")
include(NetdataUtil)
include(NetdataOptions)
include(NetdataInstallLayout)
include(NetdataNdsudo)
macro(add_go_target target binary)
    add_custom_target(${target})
    file(WRITE "${CMAKE_BINARY_DIR}/${binary}" "fixture")
endmacro()
include(NetdataPluginJava)
if(NETDATA_NATIVE_PACKAGE)
    include(Packaging)
endif()
''')
        build = source / 'build'
        result = subprocess.run(['cmake', '-S', source, '-B', build, '-DCMAKE_INSTALL_PREFIX=/',
                                 *options], capture_output=True, text=True)
        if reject:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('java.plugin requires', result.stderr)
        else:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return build

    def test_disabled_by_default(self):
        build = self.configure()
        self.assertNotIn('java.plugin', (build / 'cmake_install.cmake').read_text())
        self.assertNotIn('nd-java-monitor', (build / 'cmake_install.cmake').read_text())
        self.assertFalse((build / 'java-bundle').exists())

    def test_native_packages_omit_java(self):
        build = self.configure('-DNETDATA_PACKAGE_KIND=deb')
        self.assertNotIn('plugin-java', (build / 'CPackConfig.cmake').read_text())
        self.assertNotIn('nd-java-monitor', (build / 'cmake_install.cmake').read_text())

    def test_reject_unsupported_builds(self):
        self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DSTATIC_BUILD=ON', reject=True)
        for kind in ('deb', 'rpm', 'msi'):
            with self.subTest(kind=kind):
                self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DNETDATA_PACKAGE_KIND=' + kind, reject=True)
        if not NATIVE:
            self.configure('-DENABLE_PLUGIN_JAVA=ON', reject=True)

    @unittest.skipUnless(NATIVE, 'Requires native Linux x86-64 glibc')
    def test_source_install_and_fixed_commands(self):
        build = self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DDEFAULT_FEATURE_STATE=OFF',
                               '-DENABLE_PLUGIN_SCRIPTS=OFF')
        subprocess.run(['cmake', '--build', build, '--target', 'ndsudo'], check=True, capture_output=True)
        result = subprocess.run([build / 'ndsudo', '--test', 'java-attach-v2', 'extra'],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn('takes no arguments', result.stderr)
        for name in ('java-attach', 'java-attach-v1', 'java-discover-v1'):
            old = subprocess.run([build / 'ndsudo', '--test', name], capture_output=True)
            self.assertEqual(old.returncode, 3, name)

        bundle = build / 'java-bundle/install'
        bundle_files = ('runtime/bin/java', 'attach/NetdataAttach.class', 'opentelemetry-javaagent.jar',
                        'opentelemetry-javaagent.LICENSE', 'netdata-javaagent-extension.jar', 'VERSIONS')
        for name in bundle_files:
            path = bundle / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b'fixture')
            path.chmod(0o666)
        stage = build / 'stage'
        subprocess.run(['cmake', '--install', build, '--component', 'plugin-java', '--prefix', stage],
                       check=True, capture_output=True)
        # User configuration belongs to the operator; only stock files are delivered.
        self.assertFalse((stage / 'etc').exists())
        config = ROOT / 'src/go/plugin/java/config'
        self.assertEqual((stage / PLUGIN_CONFIG).read_text(), (config / 'java.conf').read_text())
        self.assertEqual((stage / JOB_CONFIG).read_text(), (config / 'java/java.conf').read_text())
        self.assertEqual((stage / RULE_CONFIG).read_text(), (config / 'java/sd/jvm.conf').read_text())
        # Nothing is loaded into an application by default.
        self.assertRegex((stage / JOB_CONFIG).read_text(), r'\A(#.*\n|\n)+\Z')
        self.assertEqual(re.findall(r'^[^#]*"load" (.+?) *}}$', (stage / RULE_CONFIG).read_text(), re.M), ['"never"'])
        for name in (*bundle_files, 'opentelemetry-javaagent.properties'):
            self.assertTrue((stage / DATA / name).is_file(), name)
        # Every JVM loads the extension from the path of the final installation.
        settings = (stage / DATA / 'opentelemetry-javaagent.properties').read_text().splitlines()
        self.assertIn('otel.javaagent.extensions=/usr/share/netdata/java/netdata-javaagent-extension.jar', settings)
        for path in (PLUGINS / 'java.plugin', PLUGINS / 'nd-java-monitor', DATA / 'runtime/bin/java'):
            self.assertEqual((stage / path).stat().st_mode & 0o7777, 0o755)
        for path in (stage / DATA).rglob('*'):
            self.assertEqual(path.stat().st_mode & 0o022, 0, path)


if __name__ == '__main__':
    unittest.main()
