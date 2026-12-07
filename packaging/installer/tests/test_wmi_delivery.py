#!/usr/bin/env python3
"""Validate wmi.plugin platform defaults, native packaging and privileges without a full build."""
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGIN = 'usr/libexec/netdata/plugins.d/wmi.plugin'
FILELIST = '%attr(0750,root,netdata) %caps(cap_net_raw=ep) /usr/libexec/netdata/plugins.d/wmi.plugin'


def cpack_line(config, key):
    return next((line for line in config.splitlines() if line.startswith('set(' + key + ' ')), '')


@unittest.skipUnless(shutil.which('cmake'), 'CMake is required')
class WMIDeliveryTests(unittest.TestCase):
    def configure(self, platform='Linux', *options, os_release=None):
        temporary = tempfile.TemporaryDirectory(prefix='netdata-wmi-delivery-')
        self.addCleanup(temporary.cleanup)
        source = Path(temporary.name)
        if os_release is not None:
            release_file = source / 'os-release'
            release_file.write_text(os_release)
            options += ('-DOS_LINUX=ON', '-DOS_RELEASE_PATH=' + str(release_file))
        (source / 'src').symlink_to(ROOT / 'src', target_is_directory=True)
        for name in ('LICENSE', 'README.md'):
            (source / name).symlink_to(ROOT / name)
        (source / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.20)
project(WMIDelivery NONE)
list(APPEND CMAKE_MODULE_PATH "''' + str(MODULES) + '''")
include(NetdataOptions)
set(NETDATA_PACKAGE_VERSION 1.2.3)
set(NETDATA_STAGE_HOST_FILES TRUE)
set(PKG_FILES_PATH "''' + str(ROOT / 'packaging/cmake/pkg-files') + '''")
set(PKG_DOC_DEST usr/share/doc)
set(PLUGINS_DEST usr/libexec/netdata/plugins.d)
set(LIBCONFIG_DEST usr/lib/netdata/conf.d)
include(NetdataUtil)
macro(add_go_target target binary)
  file(WRITE "${CMAKE_BINARY_DIR}/${binary}" "fixture binary")
endmacro()
function(add_custom_command)
endfunction()
include(NetdataPluginWMI)
include(Packaging)
if(ENABLE_PLUGIN_WMI)
  file(WRITE "${CMAKE_BINARY_DIR}/wmi-enabled" "ON")
else()
  file(WRITE "${CMAKE_BINARY_DIR}/wmi-enabled" "OFF")
endif()
''')
        if platform == 'Windows':
            # NetdataPlatform requires the MSI prefix and enables the RC language; any executable passes as the
            # resource compiler because nothing is compiled.
            options += ('-DCMAKE_INSTALL_PREFIX=/opt/netdata', '-DCMAKE_RC_COMPILER=' + shutil.which('true'))
        build = source / 'build'
        result = subprocess.run(['cmake', '-S', str(source), '-B', str(build),
                                 '-DCMAKE_SYSTEM_NAME=' + platform, *options],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return build

    def test_platform_and_feature_defaults(self):
        for platform, options, expected in (
                ('Linux', (), 'ON'),
                ('Linux', ('-DDEFAULT_FEATURE_STATE=OFF',), 'OFF'),
                ('Linux', ('-DENABLE_PLUGIN_WMI=OFF',), 'OFF'),
                ('Linux', ('-DDEFAULT_FEATURE_STATE=OFF', '-DENABLE_PLUGIN_WMI=ON'), 'ON'),
                ('Windows', (), 'ON'),
                ('Windows', ('-DDEFAULT_FEATURE_STATE=OFF',), 'OFF'),
                ('Windows', ('-DENABLE_PLUGIN_WMI=OFF',), 'OFF'),
                ('Darwin', (), 'OFF'),
                ('FreeBSD', (), 'OFF'),
                ('Darwin', ('-DENABLE_PLUGIN_WMI=ON',), 'ON'),
                ('FreeBSD', ('-DENABLE_PLUGIN_WMI=ON',), 'ON')):
            with self.subTest(platform=platform, options=options):
                build = self.configure(platform, *options)
                self.assertEqual((build / 'wmi-enabled').read_text(), expected)
                components = cpack_line((build / 'CPackConfig.cmake').read_text(), 'CPACK_COMPONENTS_ALL')
                self.assertEqual('plugin-wmi' in components, expected == 'ON')

    def test_native_metadata_and_component_install(self):
        build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=deb')
        config = (build / 'CPackConfig.cmake').read_text()
        for fragment in (
                'set(CPACK_DEBIAN_PLUGIN-WMI_PACKAGE_NAME "netdata-plugin-wmi")',
                'set(CPACK_DEBIAN_PLUGIN-WMI_PACKAGE_PREDEPENDS "netdata-user, libcap2-bin")',
                'set(CPACK_RPM_PLUGIN-WMI_PACKAGE_NAME "netdata-plugin-wmi")',
                'set(CPACK_RPM_PLUGIN-WMI_PACKAGE_REQUIRES "netdata = 1.2.3")',
                FILELIST,
                '/deb/plugin-wmi/postinst'):
            self.assertIn(fragment, config)
        # The Agent recommends the plugin: installed by default, never required.
        self.assertIn('netdata-plugin-wmi', cpack_line(config, 'CPACK_DEBIAN_NETDATA_PACKAGE_RECOMMENDS'))
        for key in ('CPACK_DEBIAN_NETDATA_PACKAGE_DEPENDS', 'CPACK_DEBIAN_NETDATA_PACKAGE_SUGGESTS',
                    'CPACK_RPM_NETDATA_PACKAGE_REQUIRES'):
            self.assertNotIn('netdata-plugin-wmi', cpack_line(config, key), key)
        destination = build / 'stage'
        result = subprocess.run(['cmake', '--install', str(build), '--prefix', str(destination),
                                 '--component', 'plugin-wmi'], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        staged = sorted(str(path.relative_to(destination)) for path in destination.rglob('*') if path.is_file())
        self.assertEqual(staged, [
            'usr/lib/netdata/conf.d/wmi.conf',
            'usr/lib/netdata/conf.d/wmi/windows.conf',
            PLUGIN,
            'usr/share/doc/netdata-plugin-wmi/copyright'])
        self.assertTrue(os.access(destination / PLUGIN, os.X_OK))

    def test_rpm_recommendation_follows_weak_dependency_tier(self):
        for distro, version, weak_deps in (
                ('centos', '7', False), ('centos', '10', True), ('amzn', '2', False),
                ('amzn', '2023', True), ('fedora', '43', True), ('opensuse-leap', '15.6', True)):
            for enabled in (True, False):
                with self.subTest(distro=distro, version=version, enabled=enabled):
                    build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=rpm',
                                           '-DENABLE_PLUGIN_WMI=' + ('ON' if enabled else 'OFF'),
                                           os_release=f'ID={distro}\nVERSION_ID={version}\n')
                    config = (build / 'CPackConfig.cmake').read_text()
                    self.assertNotIn('netdata-plugin-wmi', cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_REQUIRES'))
                    self.assertNotIn('netdata-plugin-wmi', cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_SUGGESTS'))
                    recommends = cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_RECOMMENDS')
                    self.assertEqual('netdata-plugin-wmi = 1.2.3' in recommends, enabled and weak_deps)

    def test_rpm_payload_waits_for_the_netdata_account(self):
        for distro, version, predep in (('centos', '9', True), ('fedora', '43', False),
                                        ('opensuse-leap', '15.6', False)):
            with self.subTest(distro=distro, version=version):
                build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=rpm',
                                       os_release=f'ID={distro}\nVERSION_ID={version}\n')
                config = (build / 'CPackConfig.cmake').read_text()
                dependency = 'set(CPACK_RPM_PLUGIN-WMI_PACKAGE_REQUIRES_PRE "netdata-user >= 1.2.3")'
                self.assertEqual(dependency in config, predep)


class WMIPrivilegeTests(unittest.TestCase):
    def commands(self, *names, failing=()):
        """A PATH directory with recording stubs for the named commands."""
        temporary = tempfile.TemporaryDirectory(prefix='netdata-wmi-commands-')
        self.addCleanup(temporary.cleanup)
        directory = Path(temporary.name)
        for name in names:
            command = directory / name
            status = 1 if name in failing else 0
            command.write_text('#!/bin/sh\nprintf "%s" "' + name + '"\nprintf " %s" "$@"\nprintf "\\n"\n'
                               f'exit {status}\n')
            command.chmod(0o755)
        return directory

    def test_source_installer_platform_default_and_overrides(self):
        source = (ROOT / 'netdata-installer.sh').read_text()
        begin = source.index('DONOTSTART=0')
        end = source.index('\ndone', source.index('while [ -n "${1}" ]; do', begin)) + len('\ndone')
        script = 'uname() { printf "%s\\n" "$TEST_PLATFORM"; }\n' + source[begin:end]
        script += '\nprintf "%s\\n" "$ENABLE_WMI"\n'
        for platform, options, expected in (('Linux', (), '1'), ('FreeBSD', (), '0'), ('Darwin', (), '0'),
                                            ('Darwin', ('--enable-plugin-wmi',), '1'),
                                            ('Linux', ('--disable-plugin-wmi',), '0'),
                                            ('Linux', ('--disable-go',), '0'),
                                            ('Linux', ('--disable-go', '--enable-plugin-wmi'), '1'),
                                            ('Linux', ('--disable-plugin-go',), '1')):
            with self.subTest(platform=platform, options=options):
                result = subprocess.run(['bash', '-c', script, 'installer-fixture', *options],
                                        capture_output=True, text=True,
                                        env=dict(os.environ, TEST_PLATFORM=platform))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_source_installer_grants_capability_on_linux_outside_containers(self):
        source = (ROOT / 'netdata-installer.sh').read_text()
        begin = source.index('  if [ -f "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/wmi.plugin" ]; then')
        end = source.index('  if [ -f "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/snmp-trap-profile-gen" ]',
                           begin)
        prefix = ('run() { printf "%s\\n" "$*"; [ "$1" != setcap ] || [ -z "$TEST_SETCAP_FAIL" ]; }\n'
                  'warning() { printf "warning\\n"; }\n'
                  'iscontainer() { [ -n "$TEST_CONTAINER" ]; }\n'
                  'uname() { printf "%s\\n" "$TEST_PLATFORM"; }\n')
        with_setcap = self.commands('setcap')
        without_setcap = self.commands()
        with tempfile.TemporaryDirectory(prefix='netdata-wmi-installer-') as temporary:
            plugin = Path(temporary) / PLUGIN
            plugin.parent.mkdir(parents=True)
            plugin.touch()
            capability = f'setcap cap_net_raw+ep {plugin}'
            for name, environment, path, expected in (
                    ('linux', {}, with_setcap, [capability]),
                    ('container', {'TEST_CONTAINER': '1'}, with_setcap, ['warning']),
                    ('no setcap', {}, without_setcap, ['warning']),
                    ('setcap fails', {'TEST_SETCAP_FAIL': '1'}, with_setcap, [capability, 'warning']),
                    ('macos', {'TEST_PLATFORM': 'Darwin'}, without_setcap, [])):
                with self.subTest(case=name):
                    env = dict(TEST_PLATFORM='Linux', NETDATA_PREFIX=temporary, PATH=str(path))
                    env.update(environment)
                    result = subprocess.run(['/bin/sh', '-c', prefix + source[begin:end]],
                                            capture_output=True, text=True, env=env)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.splitlines(), expected)

    def test_static_installer_assigns_mode_and_capability_without_setuid(self):
        source = (ROOT / 'packaging/makeself/install-or-update.sh').read_text()
        begin = source.index('progress "changing plugins ownership and permissions"')
        loop = source.index('for x in otel-plugin', begin)
        end = source.index('\ndone\n', loop) + len('\ndone\n')
        prefix = ('progress() { :; }\nwarning() { printf "warning\\n"; }\nNETDATA_GROUP=netdata\n'
                  'run() { printf "%s\\n" "$*"; [ "$1" != setcap ] || [ -z "$TEST_SETCAP_FAIL" ]; }\n')
        owner, mode, capability = (f'chown root:netdata {PLUGIN}', f'chmod 0750 {PLUGIN}',
                                   f'setcap cap_net_raw=ep {PLUGIN}')
        with tempfile.TemporaryDirectory(prefix='netdata-wmi-static-') as temporary:
            (Path(temporary) / PLUGIN).parent.mkdir(parents=True)
            (Path(temporary) / PLUGIN).touch()
            for name, environment, path, expected in (
                    ('setcap', {}, self.commands('setcap'), [owner, capability, mode]),
                    ('setcap fails', {'TEST_SETCAP_FAIL': '1'}, self.commands('setcap'),
                     [owner, capability, 'warning', mode]),
                    ('no setcap', {}, self.commands(), [owner, 'warning', mode])):
                with self.subTest(case=name):
                    env = dict(environment, PATH=str(path))
                    result = subprocess.run(['/bin/bash', '-c', prefix + source[begin:end]],
                                            cwd=temporary, capture_output=True, text=True, env=env)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    operations = [line for line in result.stdout.splitlines()
                                  if line == 'warning' or line.endswith(' ' + PLUGIN)]
                    self.assertEqual(operations, expected)

    def test_debian_postinst_assigns_mode_then_capability(self):
        script = str(ROOT / 'packaging/cmake/pkg-files/deb/plugin-wmi/postinst')
        expected = [f'chown root:netdata /{PLUGIN}', f'chmod 0750 /{PLUGIN}', f'setcap cap_net_raw+ep /{PLUGIN}']
        for failing in ((), ('setcap',)):
            with self.subTest(failing=failing):
                commands = self.commands('chown', 'chmod', 'setcap', failing=failing)
                result = subprocess.run(['sh', script, 'configure'], capture_output=True, text=True,
                                        env=dict(os.environ, PATH=str(commands) + ':' + os.environ['PATH']))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines(), expected)
                self.assertEqual('CAP_NET_RAW' in result.stderr, bool(failing))
        commands = self.commands('chown', 'chmod', 'setcap')
        result = subprocess.run(['sh', script, 'remove'], capture_output=True, text=True,
                                env=dict(os.environ, PATH=str(commands) + ':' + os.environ['PATH']))
        self.assertEqual((result.returncode, result.stdout), (0, ''))

    def test_runtime_check_requires_wmi_plugin_with_group_only_mode(self):
        source = (ROOT / 'packaging/runtime-check.sh').read_text()
        functions = source[:source.index('\nwait_for localhost 19999 netdata\n')]
        checks = source[source.index('NETDATA_LIBEXEC_PARTS="$(libexec_parts)"'):]
        parts = subprocess.check_output(['sh', '-c', functions + '\nlibexec_parts'], text=True,
                                        env=dict(os.environ, NETDATA_SKIP_LIBEXEC_PARTS='')).split()
        self.assertIn('plugins.d/wmi.plugin', parts)
        stat = 'stat() { if [ "$2" = "%a" ]; then echo "$TEST_MODE"; else echo "$TEST_OWNER"; fi; }\n'
        script = functions + '\ncheck_systemd_capability_bounding_set() { return 0; }\n' + stat + checks
        with tempfile.TemporaryDirectory(prefix='netdata-wmi-runtime-check-') as temporary:
            root = Path(temporary)
            for part in parts:
                if part == 'plugins.d/ipmi.plugin':
                    continue
                binary = root / part
                binary.parent.mkdir(parents=True, exist_ok=True)
                binary.touch()
                binary.chmod(0o755)
            for mode, owner, status in (('750', 'root:netdata', 0), ('755', 'root:netdata', 1),
                                        ('4750', 'root:netdata', 1), ('750', 'root:root', 1)):
                with self.subTest(mode=mode, owner=owner):
                    result = subprocess.run(['sh', '-c', script], capture_output=True, text=True,
                                            env=dict(os.environ, NETDATA_LIBEXEC_PREFIX=str(root),
                                                     NETDATA_SKIP_LIBEXEC_PARTS='freeipmi|xenstat|cups|ipmi',
                                                     TEST_MODE=mode, TEST_OWNER=owner))
                    self.assertEqual(result.returncode, status, result.stdout + result.stderr)
                    if status:
                        self.assertIn(f'wmi.plugin has {mode} {owner}, expected 750 root:netdata', result.stdout)
            (root / 'plugins.d/wmi.plugin').unlink()
            result = subprocess.run(['sh', '-c', script], capture_output=True, text=True,
                                    env=dict(os.environ, NETDATA_LIBEXEC_PREFIX=str(root),
                                             NETDATA_SKIP_LIBEXEC_PARTS='freeipmi|xenstat|cups|ipmi'))
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertIn(str(root / 'plugins.d/wmi.plugin') + ' is missing', result.stdout)

    def test_docker_image_makes_wmi_setuid_and_verifies_every_listed_plugin(self):
        source = (ROOT / 'packaging/docker/Dockerfile').read_text()
        loops = []
        start = 0
        for _ in range(2):
            begin = source.index('for name in cgroup-network', start)
            end = source.index('done', begin) + len('done')
            loops.append(source[begin:end].replace('\\\n', ''))
            start = end
        stat = ''
        if sys.platform == 'darwin':
            stat_mode = 'import os, sys; print(format(os.stat(sys.argv[1]).st_mode & 0o7777, "o"))'
            stat = 'stat() { ' + shlex.quote(sys.executable) + ' -c ' + shlex.quote(stat_mode) + ' "$3"; }\n'
        with tempfile.TemporaryDirectory(prefix='netdata-wmi-docker-') as temporary:
            plugin = Path(temporary) / 'wmi.plugin'
            plugin.touch()
            plugin.chmod(0o755)
            builder = loops[0].replace('/app/usr/libexec/netdata/plugins.d', temporary)
            final = stat + loops[1].replace('/usr/libexec/netdata/plugins.d', temporary)
            result = subprocess.run(['sh', '-c', final], capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0, 'the final stage must reject a listed plugin without setuid')
            result = subprocess.run(['sh', '-c', builder], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(plugin.stat().st_mode & 0o7777, 0o4755)
            result = subprocess.run(['sh', '-c', final], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            plugin.unlink()
            for loop in (builder, final):
                result = subprocess.run(['sh', '-c', loop], capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, 'an absent plugin must not fail the image build')


if __name__ == '__main__':
    unittest.main()
