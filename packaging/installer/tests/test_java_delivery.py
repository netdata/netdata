#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise source installation and build selection without downloading a JDK."""

import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGINS = Path('usr/libexec/netdata/plugins.d')
DATA = Path('usr/share/netdata/java')
PLUGIN_CONFIG = Path('usr/lib/netdata/conf.d/java.conf')
JOB_CONFIG = Path('usr/lib/netdata/conf.d/java/java.conf')
RULE_CONFIG = Path('usr/lib/netdata/conf.d/java/sd/jvm.conf')
LAUNCHER = 'netdata-java-start.jar'
BUNDLE_FILES = ('runtime/bin/java', 'attach/NetdataAttach.class', 'attach/org/netdata/start/Eligibility.class',
                'attach/org/netdata/start/Memory.class', 'opentelemetry-javaagent.jar',
                'opentelemetry-javaagent.LICENSE', 'opentelemetry-javaagent.properties',
                'netdata-javaagent-extension.jar', LAUNCHER, 'VERSIONS', 'remove.sh', 'start.env')
SUDO = [] if os.geteuid() == 0 else ['sudo', '-n']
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


    def test_option_in_a_command_follows_start_env(self):
        # Between the shell command and the start of Java, no process shows that it needs the launcher. So the command
        # must do without it from the first step of a removal, which is seconds before the launcher can go.
        readme = (ROOT / 'src/go/plugin/java/README.md').read_text()
        option = re.search(r'^java (\$\(.*\)) -jar ', readme, re.M).group(1)
        with tempfile.TemporaryDirectory() as directory:
            command = f"echo {option.replace(f'/{DATA}', directory)} -jar orders.jar"
            launcher = Path(directory, LAUNCHER)
            for file in (launcher, Path(directory, 'start.env')):
                file.touch()
            for expected in (f'-javaagent:{launcher} -jar orders.jar\n', '-jar orders.jar\n'):
                result = subprocess.run(['/bin/sh', '-c', command], capture_output=True, text=True)
                self.assertEqual((result.stdout, result.stderr), (expected, ''))
                Path(directory, 'start.env').unlink(missing_ok=True)


def is_root_possible():
    try:
        return subprocess.run([*SUDO, 'true'], capture_output=True).returncode == 0
    except FileNotFoundError:
        return False


@unittest.skipUnless(platform.system() == 'Linux' and is_root_possible(), 'Requires root on Linux')
class JavaRemovalTests(unittest.TestCase):
    """Runs the installed script and its callers. Only root can see whether an application needs the launcher."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='netdata java removal ')
        self.addCleanup(temporary.cleanup)
        self.prefix = Path(temporary.name) / 'netdata'
        self.data = self.prefix / DATA
        for name in (LAUNCHER, 'start.env', 'VERSIONS', '.new/x', 'runtime/bin/java'):
            (self.data / name).parent.mkdir(parents=True, exist_ok=True)
            (self.data / name).write_text('fixture')
        shutil.copy(ROOT / 'packaging/java/remove-bundle.sh', self.data / 'remove.sh')

    def files(self):
        return sorted(str(path.relative_to(self.prefix)) for path in self.prefix.rglob('*') if not path.is_dir())

    def start_application(self, *arguments, **environment):
        process = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(60)', *arguments],
                                   env={**os.environ, **environment})
        self.addCleanup(process.wait)
        self.addCleanup(process.kill)

    def run_shell(self, script, **environment):
        variables = [f'{name}={value}' for name, value in {'NETDATA_PREFIX': self.prefix, **environment}.items()]
        result = subprocess.run([*SUDO, 'env', *variables, '/bin/sh', '-c', script], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result

    def test_unused_bundle(self):
        self.run_shell('"$NETDATA_PREFIX/usr/share/netdata/java/remove.sh"')
        self.assertFalse(self.data.exists())
        self.assertTrue(self.data.parent.exists())

    def test_launcher_stays_for_applications_with_the_option(self):
        option = f'-javaagent:{self.data / LAUNCHER}'
        for arguments, environment in (((), {'JDK_JAVA_OPTIONS': option}), ((option,), {})):
            with self.subTest(arguments=arguments):
                self.start_application(*arguments, **environment)
                result = self.run_shell('"$NETDATA_PREFIX/usr/share/netdata/java/remove.sh"')
                self.assertEqual(self.files(), [str(DATA / LAUNCHER)])
                self.assertIn('Kept', result.stderr)
                self.doCleanups()
                self.setUp()

    def test_option_is_removed_first(self):
        # Every command that removes something fails, as if the removal ended there.
        tools = self.prefix.parent / 'tools'
        tools.mkdir()
        (tools / 'rm').write_text('#!/bin/sh\necho "$@" >> "$0.log"\n')
        (tools / 'rm').chmod(0o755)
        subprocess.run([*SUDO, 'env', f'PATH={tools}:{os.environ["PATH"]}', self.data / 'remove.sh'],
                       capture_output=True)
        removed = (tools / 'rm.log').read_text().splitlines()
        self.assertEqual(removed[0], f'-f {self.data}/start.env')
        self.assertEqual(removed[-2:], [f'-f {self.data}/{LAUNCHER}', f'-f {self.data}/remove.sh'])

    def uninstall(self, refused=False):
        """Runs the part from the stop of Netdata to the first file that is erased."""
        source = (ROOT / 'packaging/installer/netdata-uninstaller.sh').read_text()
        rm_dir = re.search(r'^rm_dir\(\) \{\n.*?^\}\n', source, re.M | re.S).group()
        begin = source.index('#### STOP NETDATA')
        end = source.index('if issystemd; then', begin)
        self.run_shell('KEEP_JAVA_LAUNCHER=0\nrun() { "$@"; }\nuser_input() { return 0; }\ninfo() { :; }\n'
                       'stop_all_netdata() { :; }\n'
                       f'remove_dem_runtime_or_exit() {{ {"exit 0" if refused else ":"}; }}\n'
                       + rm_dir + source[begin:end] + 'rm_dir "$NETDATA_PREFIX/"\nexit 0')

    def test_uninstaller(self):
        self.uninstall()
        self.assertFalse(self.prefix.exists())

    def test_uninstaller_keeps_the_launcher(self):
        self.start_application(JDK_JAVA_OPTIONS=f'-javaagent:{self.data / LAUNCHER}')
        self.uninstall()
        self.assertEqual(self.files(), [str(DATA / LAUNCHER)])

    def test_uninstaller_that_refuses_erases_nothing(self):
        before = self.files()
        self.uninstall(refused=True)
        self.assertEqual(self.files(), before)

    def install_without_java_plugin(self, run='"$@"', **environment):
        installer = (ROOT / 'netdata-installer.sh').read_text()
        begin = installer.index('java_bundle=')
        block = installer[begin:installer.index('\nfi\n', begin) + len('\nfi\n')]
        return self.run_shell(f'run() {{ {run}; }}\nprogress() {{ :; }}\nfatal() {{ echo failed; exit 0; }}\n'
                              + block + 'echo finished', **{'ENABLE_JAVA': 0, **environment}).stdout

    def add_plugin(self):
        """Returns the files that a build without the plugin must keep."""
        other = [PLUGINS / 'go.d.plugin', Path('etc/netdata/java/java.conf')]
        plugin = [PLUGINS / 'java.plugin', PLUGINS / 'nd-java-monitor', PLUGIN_CONFIG, JOB_CONFIG, RULE_CONFIG]
        for path in (*other, *plugin):
            (self.prefix / path).parent.mkdir(parents=True, exist_ok=True)
            (self.prefix / path).write_text('fixture')
        return sorted(map(str, other))

    def test_installer_without_java_plugin(self):
        other = self.add_plugin()
        before = self.files()
        self.assertEqual(self.install_without_java_plugin(ENABLE_JAVA=1), 'finished\n')
        self.assertEqual(self.files(), before)
        self.assertEqual(self.install_without_java_plugin(), 'finished\n')
        self.assertEqual(self.files(), other)
        # Nothing is left to do for the next update.
        self.assertEqual(self.install_without_java_plugin(run='echo "$@"'), 'finished\n')

    def test_next_installer_finishes_an_interrupted_removal(self):
        other = self.add_plugin()
        # The script waits after it has removed most files.
        tools = self.prefix.parent / 'tools'
        tools.mkdir()
        (tools / 'sleep').write_text('#!/bin/sh\nkill -9 "$PPID"\n')
        (tools / 'sleep').chmod(0o755)
        self.assertEqual(self.install_without_java_plugin(PATH=f'{tools}:{os.environ["PATH"]}'), 'failed\n')
        self.assertFalse((self.data / 'start.env').exists())
        # Then the installer ends after each command.
        runs = 0
        while self.install_without_java_plugin(run='"$@"; exit 0') != 'finished\n':
            runs += 1
            self.assertLess(runs, 10)
        self.assertEqual(runs, 5)
        self.assertEqual(self.files(), other)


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

    def install(self, build, stage, contents, check=True):
        bundle = build / 'java-bundle/install'
        for name in BUNDLE_FILES:
            path = bundle / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(contents)
            path.chmod(0o666)
        return subprocess.run(['cmake', '--install', build, '--component', 'plugin-java', '--prefix', stage],
                              check=check, capture_output=True, umask=0)

    @unittest.skipUnless(NATIVE, 'Requires native Linux x86-64 glibc')
    def test_update_replaces_files_in_use(self):
        build = self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DDEFAULT_FEATURE_STATE=OFF', '-DENABLE_PLUGIN_SCRIPTS=OFF')
        stage = build / 'stage'
        self.install(build, stage, 'old')
        # A JVM reads its JAR files for as long as it runs.
        with open(stage / DATA / LAUNCHER) as launcher, open(stage / DATA / 'opentelemetry-javaagent.jar') as agent:
            self.install(build, stage, 'new')
            self.assertEqual([launcher.read(), agent.read()], ['old', 'old'])
        for name in BUNDLE_FILES:
            self.assertEqual((stage / DATA / name).read_text(), 'new', name)
        self.assertFalse((stage / DATA / '.new').exists())

    @unittest.skipUnless(NATIVE, 'Requires native Linux x86-64 glibc')
    def test_interrupted_install_offers_no_option(self):
        build = self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DDEFAULT_FEATURE_STATE=OFF', '-DENABLE_PLUGIN_SCRIPTS=OFF')
        for name in ('opentelemetry-javaagent.jar', LAUNCHER):
            with self.subTest(file=name):
                stage = build / name
                (stage / DATA / name / 'blocked').mkdir(parents=True)
                self.assertNotEqual(self.install(build, stage, 'new', check=False).returncode, 0)
                self.assertFalse((stage / DATA / 'start.env').exists())
                self.assertEqual((stage / DATA / LAUNCHER).is_file(), False)

    @unittest.skipUnless(NATIVE, 'Requires native Linux x86-64 glibc')
    def test_source_install_and_fixed_commands(self):
        build = self.configure('-DENABLE_PLUGIN_JAVA=ON', '-DDEFAULT_FEATURE_STATE=OFF',
                               '-DENABLE_PLUGIN_SCRIPTS=OFF')
        subprocess.run(['cmake', '--build', build, '--target', 'ndsudo'], check=True, capture_output=True)
        for name in ('java-attach-v2', 'java-check-v2'):
            result = subprocess.run([build / 'ndsudo', '--test', name, 'extra'], capture_output=True, text=True)
            self.assertEqual(result.returncode, 2, name)
            self.assertIn('takes no arguments', result.stderr)
        for name in ('java-attach', 'java-attach-v1', 'java-discover-v1'):
            old = subprocess.run([build / 'ndsudo', '--test', name], capture_output=True)
            self.assertEqual(old.returncode, 3, name)

        stage = build / 'stage'
        self.install(build, stage, 'fixture')
        # User configuration belongs to the operator; only stock files are delivered.
        self.assertFalse((stage / 'etc').exists())
        config = ROOT / 'src/go/plugin/java/config'
        self.assertEqual((stage / PLUGIN_CONFIG).read_text(), (config / 'java.conf').read_text())
        self.assertEqual((stage / JOB_CONFIG).read_text(), (config / 'java/java.conf').read_text())
        self.assertEqual((stage / RULE_CONFIG).read_text(), (config / 'java/sd/jvm.conf').read_text())
        # Nothing is loaded into an application by default.
        self.assertRegex((stage / JOB_CONFIG).read_text(), r'\A(#.*\n|\n)+\Z')
        discovery = (stage / RULE_CONFIG).read_text()
        self.assertEqual(re.findall(r'^ *load: *(.*)$', discovery, re.M), ['never'])
        self.assertEqual(re.findall(r'^[^#]*"load" (.+?) *}}$', discovery, re.M), ['.Load'])
        for name in BUNDLE_FILES:
            self.assertTrue((stage / DATA / name).is_file(), name)
        # Every JVM loads the files from the path of the final installation.
        option = [line for line in (build / 'start.env').read_text().splitlines() if not line.startswith('#')]
        self.assertEqual(option, [f'JDK_JAVA_OPTIONS=-javaagent:/{DATA / LAUNCHER}'])
        settings = (build / 'opentelemetry-javaagent.properties').read_text().splitlines()
        self.assertIn('otel.javaagent.extensions=/usr/share/netdata/java/netdata-javaagent-extension.jar', settings)
        for path in (PLUGINS / 'java.plugin', PLUGINS / 'nd-java-monitor', DATA / 'runtime/bin/java',
                     DATA / 'remove.sh'):
            self.assertEqual((stage / path).stat().st_mode & 0o7777, 0o755)
        for path in (stage / DATA).rglob('*'):
            self.assertEqual(path.stat().st_mode & 0o022, 0, path)


if __name__ == '__main__':
    unittest.main()
