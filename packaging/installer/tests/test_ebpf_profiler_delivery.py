#!/usr/bin/env python3
"""Validate how ebpf-profiler.plugin is delivered: native metadata, staging, permissions and the systemd drop-in."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGIN = 'usr/libexec/netdata/plugins.d/ebpf-profiler.plugin'
DROPIN = 'netdata.service.d/ebpf-profiler.conf'


@unittest.skipUnless(shutil.which('cmake'), 'CMake is required')
class EbpfProfilerPackageTests(unittest.TestCase):
    def configure(self, *options, native=True, os_release=None):
        temporary = tempfile.TemporaryDirectory(prefix='netdata-profiler-delivery-')
        self.addCleanup(temporary.cleanup)
        source = Path(temporary.name)
        if os_release is not None:
            release_file = source / 'os-release'
            release_file.write_text(os_release)
            options += ('-DOS_RELEASE_PATH=' + str(release_file),)
        (source / 'src').symlink_to(ROOT / 'src', target_is_directory=True)
        for name in ('LICENSE', 'README.md'):
            (source / name).symlink_to(ROOT / name)
        (source / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.16.0...3.30)
project(EbpfProfilerDelivery NONE)
list(APPEND CMAKE_MODULE_PATH "''' + str(MODULES) + '''")
include(NetdataOptions)
set(NETDATA_PACKAGE_VERSION 1.2.3)
set(NETDATA_STAGE_HOST_FILES ''' + ('TRUE' if native else 'FALSE') + ''')
set(NETDATA_STAGE_SERVICE_TOOLBOX TRUE)
if(NETDATA_PACKAGE_KIND STREQUAL "rpm")
  set(HOST_SYSTEMD_UNIT_DEST usr/lib/systemd/system)
else()
  set(HOST_SYSTEMD_UNIT_DEST lib/systemd/system)
endif()
set(SYSTEM_DEST usr/lib/netdata/system)
set(PKG_FILES_PATH "''' + str(ROOT / 'packaging/cmake/pkg-files') + '''")
set(PKG_DOC_DEST usr/share/doc)
set(PLUGINS_DEST usr/libexec/netdata/plugins.d)
set(LIBCONFIG_DEST usr/lib/netdata/conf.d)
include(NetdataUtil)
function(add_go_target target binary)
  file(WRITE "${CMAKE_BINARY_DIR}/${binary}" "fixture binary")
endfunction()
include(NetdataPluginEbpfProfiler)
include(Packaging)
file(WRITE "${CMAKE_BINARY_DIR}/profiler-enabled" "${ENABLE_PLUGIN_EBPF_PROFILER}")
''')
        build = source / 'build'
        result = subprocess.run(['cmake', '-S', str(source), '-B', str(build), '-DCMAKE_SYSTEM_NAME=Linux',
                                 '-DCMAKE_SYSTEM_PROCESSOR=x86_64', '-DOS_LINUX=ON', '-DCPU_X86_64=ON', *options],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return build

    def stage(self, build):
        destination = build / 'stage'
        result = subprocess.run(['cmake', '--install', str(build), '--prefix', str(destination),
                                 '--component', 'plugin-ebpf-profiler'], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return destination

    def test_off_by_default_and_absent_from_package_metadata(self):
        for kind in ('deb', 'rpm'):
            with self.subTest(kind=kind):
                build = self.configure('-DNETDATA_PACKAGE_KIND=' + kind)
                self.assertIn((build / 'profiler-enabled').read_text(), ('OFF', 'False'))
                self.assertNotIn('ebpf-profiler', (build / 'CPackConfig.cmake').read_text().lower())

    def test_native_metadata_and_component_install(self):
        for kind, unit_dir in (('deb', 'lib/systemd/system'), ('rpm', 'usr/lib/systemd/system')):
            with self.subTest(kind=kind):
                build = self.configure('-DNETDATA_PACKAGE_KIND=' + kind, '-DENABLE_PLUGIN_EBPF_PROFILER=ON')
                config = (build / 'CPackConfig.cmake').read_text()
                for fragment in (
                        'set(CPACK_DEBIAN_PLUGIN-EBPF-PROFILER_PACKAGE_NAME "netdata-plugin-ebpf-profiler")',
                        'set(CPACK_DEBIAN_PLUGIN-EBPF-PROFILER_PACKAGE_PREDEPENDS "netdata-user")',
                        'set(CPACK_RPM_PLUGIN-EBPF-PROFILER_PACKAGE_NAME "netdata-plugin-ebpf-profiler")',
                        'set(CPACK_RPM_PLUGIN-EBPF-PROFILER_PACKAGE_REQUIRES "netdata = 1.2.3")',
                        'set(CPACK_COMPONENT_PLUGIN-EBPF-PROFILER_DEPENDS "netdata")',
                        '%attr(4750,root,netdata) /' + PLUGIN,
                        '%attr(0644,root,root) /usr/lib/systemd/system/' + DROPIN,
                        '/deb/plugin-ebpf-profiler/postinst',
                        '/deb/plugin-ebpf-profiler/postrm',
                        '/rpm/plugin-ebpf-profiler/post"',
                        '/rpm/plugin-ebpf-profiler/postun"'):
                    self.assertIn(fragment, config)
                lines = config.splitlines()
                components = next(line for line in lines if line.startswith('set(CPACK_COMPONENTS_ALL '))
                self.assertIn('plugin-ebpf-profiler', components)
                # Suggested by the main package, never required or recommended.
                for key in ('CPACK_DEBIAN_NETDATA_PACKAGE_DEPENDS', 'CPACK_DEBIAN_NETDATA_PACKAGE_RECOMMENDS',
                            'CPACK_RPM_NETDATA_PACKAGE_REQUIRES', 'CPACK_RPM_NETDATA_PACKAGE_RECOMMENDS'):
                    line = next((line for line in lines if line.startswith('set(' + key + ' ')), '')
                    self.assertNotIn('ebpf-profiler', line, key)
                suggests = next(line for line in lines if line.startswith('set(CPACK_DEBIAN_NETDATA_PACKAGE_SUGGESTS '))
                self.assertIn('netdata-plugin-ebpf-profiler', suggests)

                destination = self.stage(build)
                expected = [PLUGIN, 'usr/lib/netdata/conf.d/ebpf-profiler.conf', unit_dir + '/' + DROPIN]
                if kind == 'deb':
                    expected.append('usr/share/doc/netdata-plugin-ebpf-profiler/copyright')
                for path in expected:
                    self.assertTrue((destination / path).is_file(), path)
                self.assertFalse((destination / 'usr/lib/netdata/system/systemd' / DROPIN).exists())
                self.assertEqual((destination / PLUGIN).stat().st_mode & 0o7777, 0o4750)
                self.assertIn('CapabilityBoundingSet=CAP_SYSLOG', (destination / unit_dir / DROPIN).read_text())

    def test_rpm_suggestion_follows_the_weak_dependency_tier(self):
        for distro, version, weak_deps in (('centos', '7', False), ('amzn', '2', False),
                                           ('centos', '10', True), ('fedora', '43', True)):
            with self.subTest(distro=distro, version=version):
                build = self.configure('-DNETDATA_PACKAGE_KIND=rpm', '-DENABLE_PLUGIN_EBPF_PROFILER=ON',
                                       os_release=f'ID={distro}\nVERSION_ID={version}\n')
                lines = (build / 'CPackConfig.cmake').read_text().splitlines()
                requires = next(line for line in lines if line.startswith('set(CPACK_RPM_NETDATA_PACKAGE_REQUIRES '))
                suggests = next((line for line in lines
                                 if line.startswith('set(CPACK_RPM_NETDATA_PACKAGE_SUGGESTS ')), '')
                self.assertNotIn('ebpf-profiler', requires)
                self.assertEqual('netdata-plugin-ebpf-profiler = 1.2.3' in suggests, weak_deps)

    def test_source_and_static_builds_stage_the_dropin_in_the_service_toolbox(self):
        build = self.configure('-DENABLE_PLUGIN_EBPF_PROFILER=ON', native=False)
        destination = self.stage(build)
        self.assertTrue((destination / 'usr/lib/netdata/system/systemd' / DROPIN).is_file())
        for unit_dir in ('lib/systemd/system', 'usr/lib/systemd/system'):
            self.assertFalse((destination / unit_dir).exists(), unit_dir)


class EbpfProfilerInstallTests(unittest.TestCase):
    def fake_commands(self, directory, names, systemctl=''):
        for name in names:
            command = directory / name
            body = systemctl if name == 'systemctl' else ''
            command.write_text('#!/bin/sh\nprintf "%s" "' + name + '"\nprintf " %s" "$@"\nprintf "\\n"\n' + body)
            command.chmod(0o755)

    def test_debian_postinst_assigns_privileges_and_keeps_a_capable_agent_running(self):
        with tempfile.TemporaryDirectory(prefix='netdata-ebpf-profiler-postinst-') as temporary:
            commands = Path(temporary)
            # The fixture Agent is this test process: its bounding set has CAP_SYSLOG unless a sandbox dropped it.
            self.fake_commands(commands, ('chown', 'chmod', 'systemctl', 'deb-systemd-invoke'),
                               systemctl='[ "$1" = show ] && echo "MainPID=' + str(os.getpid()) + '"\nexit 0\n')
            result = subprocess.run(['sh', str(ROOT / 'packaging/cmake/pkg-files/deb/plugin-ebpf-profiler/postinst'),
                                     'configure'], capture_output=True, text=True,
                                    env=dict(os.environ, PATH=str(commands) + ':' + os.environ['PATH']))
            self.assertEqual(result.returncode, 0, result.stderr)
            operations = result.stdout.splitlines()
            self.assertEqual(operations[:2], ['chown root:netdata /' + PLUGIN, 'chmod -f 4750 /' + PLUGIN])
            status = Path('/proc/self/status')
            capable = status.is_file() and any(
                line.startswith('CapBnd:') and int(line.split()[1], 16) >> 34 & 1
                for line in status.read_text().splitlines())
            if capable:
                self.assertFalse(any('try-restart' in line for line in operations), operations)

    def test_scriptlets_are_valid_posix_shell(self):
        for path in ('deb/plugin-ebpf-profiler/postinst', 'deb/plugin-ebpf-profiler/postrm',
                     'rpm/plugin-ebpf-profiler/post', 'rpm/plugin-ebpf-profiler/postun'):
            with self.subTest(path=path):
                result = subprocess.run(['sh', '-n', str(ROOT / 'packaging/cmake/pkg-files' / path)],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_static_installer_assigns_setuid_root(self):
        with tempfile.TemporaryDirectory(prefix='netdata-ebpf-profiler-permissions-') as temporary:
            root = Path(temporary)
            (root / PLUGIN).parent.mkdir(parents=True)
            (root / PLUGIN).touch()
            source = (ROOT / 'packaging/makeself/install-or-update.sh').read_text()
            begin = source.index('progress "changing plugins ownership and permissions"')
            end = source.index('for x in otel-plugin', begin)
            script = 'progress() { :; }; run() { printf "%s\\n" "$*"; }; NETDATA_GROUP=netdata\n'
            result = subprocess.run(['bash', '-c', script + source[begin:end]],
                                    cwd=root, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            operations = result.stdout.splitlines()
            self.assertLess(operations.index('chown root:netdata ' + PLUGIN), operations.index('chmod 4750 ' + PLUGIN))

    def test_source_installer_flags(self):
        source = (ROOT / 'netdata-installer.sh').read_text()
        begin = source.index('DONOTSTART=0')
        end = source.index('\ndone', source.index('while [ -n "${1}" ]; do', begin)) + len('\ndone')
        script = 'uname() { echo Linux; }\n' + source[begin:end] + '\nprintf "%s\\n" "$ENABLE_EBPF_PROFILER"\n'
        for options, expected in (((), '0'),
                                  (('--enable-plugin-ebpf-profiler',), '1'),
                                  (('--enable-plugin-ebpf-profiler', '--disable-plugin-ebpf-profiler'), '0'),
                                  (('--enable-plugin-ebpf-profiler', '--disable-go'), '0'),
                                  (('--disable-go', '--enable-plugin-ebpf-profiler'), '1')):
            with self.subTest(options=options):
                result = subprocess.run(['bash', '-c', script, 'installer-fixture', *options],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_service_installer_installs_the_staged_dropin_with_the_unit(self):
        source = (ROOT / 'system/install-service.sh.in').read_text()
        begin = source.index('  for dropin in ebpf-profiler.conf; do')
        end = source.index('  done\n', begin) + len('  done\n')
        script = ('warning() { echo "warning: $*"; }\n'
                  'install() { while [ "$#" -gt 2 ]; do shift; done; cp "$1" "$2"; }\n' + source[begin:end])
        for staged in (True, False):
            with self.subTest(staged=staged), \
                    tempfile.TemporaryDirectory(prefix='netdata-ebpf-profiler-service-') as temporary:
                toolbox, units = Path(temporary) / 'toolbox', Path(temporary) / 'units'
                units.mkdir()
                if staged:
                    (toolbox / 'systemd' / DROPIN).parent.mkdir(parents=True)
                    (toolbox / 'systemd' / DROPIN).write_text('[Service]\n')
                result = subprocess.run(['sh', '-c', script], capture_output=True, text=True,
                                        env=dict(os.environ, SVC_SOURCE=str(toolbox), SVCDIR=str(units)))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, '')
                self.assertEqual((units / DROPIN).is_file(), staged)

    def test_docker_permissions_with_the_plugin_installed_or_absent(self):
        source = (ROOT / 'packaging/docker/Dockerfile').read_text()
        for directory, boundary in (('/app/usr/libexec/netdata/plugins.d', '# Group write permissions'),
                                    ('/usr/libexec/netdata/plugins.d', 'cp -va /etc/netdata')):
            end = source.index(boundary)
            begin = source.rindex('done &&', 0, end) + len('done &&')
            block = source[begin:end].replace('\\\n', '').strip()
            self.assertTrue(block.endswith('&&'))
            for installed in (False, True):
                with self.subTest(directory=directory, installed=installed), \
                        tempfile.TemporaryDirectory(prefix='netdata-ebpf-profiler-docker-') as temporary:
                    plugin = Path(temporary) / 'ebpf-profiler.plugin'
                    if installed:
                        plugin.touch()
                        plugin.chmod(0o755)
                    script = 'chown() { printf "%s\\n" "$*"; }\n' + block[:-2].strip().replace(directory, temporary)
                    result = subprocess.run(['sh', '-c', script], capture_output=True, text=True,
                                            env=dict(os.environ, NETDATA_GID='1234'))
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    if installed:
                        self.assertEqual(plugin.stat().st_mode & 0o7777, 0o4750)
                        if directory.startswith('/usr/'):
                            self.assertEqual(result.stdout.strip(), 'root:1234 ' + str(plugin))
                    else:
                        self.assertEqual(result.stdout, '')

    def test_docker_entrypoint_gives_a_custom_user_the_plugin_group(self):
        source = (ROOT / 'packaging/docker/run.sh').read_text()
        helpers = source[source.index('# Check if user is a member'):source.index('if [ "${DISABLE_TELEMETRY')]
        setup = source[source.index('if [ "${EUID}" -eq 0 ]; then'):source.index('if mountpoint -q /etc/netdata; then')]
        setup = setup.replace('"${EUID}"', '"${TEST_EUID}"')
        commands = '''
stat() {
  case "$3" in
    */ebpf-profiler.plugin) [ "$TEST_PLUGIN_PRESENT" = yes ] && printf '201\\n' ;;
    *) return 1 ;;
  esac
}
getent() { printf 'netdata:x:201:netdata\\n'; }
usermod() { printf 'usermod %s\\n' "$*"; }
'''
        for user, installed, expected in (('custom-user', 'yes', 'usermod --append --groups 201 custom-user'),
                                          ('netdata', 'yes', None), ('root', 'yes', None),
                                          ('custom-user', 'no', None)):
            with self.subTest(user=user, installed=installed):
                environment = dict(os.environ, DOCKER_USR=user, TEST_PLUGIN_PRESENT=installed, TEST_EUID='0',
                                   NETDATA_EXTRA_APK_PACKAGES='', NETDATA_EXTRA_DEB_PACKAGES='', PGID='')
                result = subprocess.run(['bash', '-c', helpers + commands + setup],
                                        capture_output=True, text=True, env=environment)
                self.assertEqual(result.returncode, 0, result.stderr)
                operations = [line for line in result.stdout.splitlines() if line.startswith('usermod ')]
                self.assertEqual(operations, [expected] if expected else [])


if __name__ == '__main__':
    unittest.main()
