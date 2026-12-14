#!/usr/bin/env python3
"""Validate ha.plugin platform defaults, native packaging and installed modes without a full build."""
import os
import re
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
import xml.etree.ElementTree as ElementTree

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGIN = 'usr/libexec/netdata/plugins.d/ha.plugin'
FILELIST = '%attr(0750,root,netdata) /usr/libexec/netdata/plugins.d/ha.plugin'
WIX = '{http://wixtoolset.org/schemas/v4/wxs}'
FIREWALL = '{http://wixtoolset.org/schemas/v4/wxs/firewall}'


def cpack_line(config, key):
    return next((line for line in config.splitlines() if line.startswith('set(' + key + ' ')), '')


def preprocess_ha(wxs):
    """Applies the WiX preprocessor's HAPlugin define and its if blocks, the only ones netdata.wxs uses."""
    value = re.search(r'<\?define HAPlugin = (\d) \?>', wxs).group(1)
    blocks = re.compile(r'<\?if \$\(var\.HAPlugin\) = 1 \?>(.*?)<\?endif\?>', re.DOTALL)
    output = blocks.sub(lambda match: match.group(1) if value == '1' else '', wxs)
    if '<?if' in output or '<?endif' in output:
        raise ValueError('netdata.wxs has a preprocessor block the test does not evaluate')
    return output


def command_stubs(test, *names):
    """A PATH directory with stubs that print their command line."""
    temporary = tempfile.TemporaryDirectory(prefix='netdata-ha-commands-')
    test.addCleanup(temporary.cleanup)
    directory = Path(temporary.name)
    for name in names:
        command = directory / name
        command.write_text('#!/bin/sh\nprintf "%s" "' + name + '"\nprintf " %s" "$@"\nprintf "\\n"\n')
        command.chmod(0o755)
    return directory


@unittest.skipUnless(shutil.which('cmake'), 'CMake is required')
class HADeliveryTests(unittest.TestCase):
    def configure(self, platform='Linux', *options, os_release=None):
        temporary = tempfile.TemporaryDirectory(prefix='netdata-ha-delivery-')
        self.addCleanup(temporary.cleanup)
        source = Path(temporary.name)
        if os_release is not None:
            release_file = source / 'os-release'
            release_file.write_text(os_release)
            options += ('-DOS_LINUX=ON', '-DOS_RELEASE_PATH=' + str(release_file))
        (source / 'src').symlink_to(ROOT / 'src', target_is_directory=True)
        (source / 'packaging').symlink_to(ROOT / 'packaging', target_is_directory=True)
        for name in ('LICENSE', 'README.md'):
            (source / name).symlink_to(ROOT / name)
        (source / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.20)
project(HADelivery VERSION 1.2.3 LANGUAGES NONE)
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
include(NetdataMSI)
include(NetdataPluginHA)
include(Packaging)
if(ENABLE_PLUGIN_HA)
  file(WRITE "${CMAKE_BINARY_DIR}/ha-enabled" "ON")
else()
  file(WRITE "${CMAKE_BINARY_DIR}/ha-enabled" "OFF")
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
                ('Linux', ('-DENABLE_PLUGIN_HA=OFF',), 'OFF'),
                ('Linux', ('-DDEFAULT_FEATURE_STATE=OFF', '-DENABLE_PLUGIN_HA=ON'), 'ON'),
                ('Windows', (), 'ON'),
                ('Windows', ('-DDEFAULT_FEATURE_STATE=OFF',), 'OFF'),
                ('Windows', ('-DENABLE_PLUGIN_HA=OFF',), 'OFF'),
                ('Darwin', (), 'OFF'),
                ('FreeBSD', (), 'OFF'),
                ('Darwin', ('-DENABLE_PLUGIN_HA=ON',), 'ON'),
                ('FreeBSD', ('-DENABLE_PLUGIN_HA=ON',), 'ON')):
            with self.subTest(platform=platform, options=options):
                build = self.configure(platform, *options)
                self.assertEqual((build / 'ha-enabled').read_text(), expected)
                components = cpack_line((build / 'CPackConfig.cmake').read_text(), 'CPACK_COMPONENTS_ALL')
                self.assertEqual('plugin-ha' in components, expected == 'ON')

    def test_native_metadata_and_component_install(self):
        build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=deb')
        config = (build / 'CPackConfig.cmake').read_text()
        for fragment in (
                'set(CPACK_DEBIAN_PLUGIN-HA_PACKAGE_NAME "netdata-plugin-ha")',
                'set(CPACK_DEBIAN_PLUGIN-HA_PACKAGE_PREDEPENDS "netdata-user")',
                'set(CPACK_RPM_PLUGIN-HA_PACKAGE_NAME "netdata-plugin-ha")',
                'set(CPACK_RPM_PLUGIN-HA_PACKAGE_REQUIRES "netdata = 1.2.3")',
                FILELIST,
                '/deb/plugin-ha/postinst'):
            self.assertIn(fragment, config)
        self.assertNotIn('%caps', cpack_line(config, 'CPACK_RPM_PLUGIN-HA_USER_FILELIST'))
        # The Agent recommends the plugin: installed by default, never required.
        self.assertIn('netdata-plugin-ha', cpack_line(config, 'CPACK_DEBIAN_NETDATA_PACKAGE_RECOMMENDS'))
        for key in ('CPACK_DEBIAN_NETDATA_PACKAGE_DEPENDS', 'CPACK_DEBIAN_NETDATA_PACKAGE_SUGGESTS',
                    'CPACK_RPM_NETDATA_PACKAGE_REQUIRES'):
            self.assertNotIn('netdata-plugin-ha', cpack_line(config, key), key)
        destination = build / 'stage'
        result = subprocess.run(['cmake', '--install', str(build), '--prefix', str(destination),
                                 '--component', 'plugin-ha'], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        staged = sorted(str(path.relative_to(destination)) for path in destination.rglob('*') if path.is_file())
        # The stock alerts are not part of the component: the Agent installs them with every other stock alert.
        self.assertEqual(staged, [
            'usr/lib/netdata/conf.d/ha.conf',
            'usr/lib/netdata/conf.d/ha/group.conf',
            PLUGIN,
            'usr/share/doc/netdata-plugin-ha/copyright'])
        self.assertTrue(os.access(destination / PLUGIN, os.X_OK))

    def test_rpm_recommendation_follows_weak_dependency_tier(self):
        for distro, version, weak_deps in (
                ('centos', '7', False), ('centos', '10', True), ('amzn', '2', False),
                ('amzn', '2023', True), ('fedora', '43', True), ('opensuse-leap', '15.6', True)):
            for enabled in (True, False):
                with self.subTest(distro=distro, version=version, enabled=enabled):
                    build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=rpm',
                                           '-DENABLE_PLUGIN_HA=' + ('ON' if enabled else 'OFF'),
                                           os_release=f'ID={distro}\nVERSION_ID={version}\n')
                    config = (build / 'CPackConfig.cmake').read_text()
                    self.assertNotIn('netdata-plugin-ha', cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_REQUIRES'))
                    self.assertNotIn('netdata-plugin-ha', cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_SUGGESTS'))
                    recommends = cpack_line(config, 'CPACK_RPM_NETDATA_PACKAGE_RECOMMENDS')
                    self.assertEqual('netdata-plugin-ha = 1.2.3' in recommends, enabled and weak_deps)

    def test_msi_declares_the_firewall_rule_only_with_the_plugin(self):
        rendered = {}
        for options, enabled in (((), True), (('-DENABLE_PLUGIN_HA=OFF',), False)):
            with self.subTest(options=options):
                wxs = (self.configure('Windows', *options) / 'netdata.wxs').read_text()
                self.assertIn('<?define HAPlugin = ' + ('1' if enabled else '0') + ' ?>', wxs)
                package = ElementTree.fromstring(preprocess_ha(wxs))
                references = [element.get('Id') for element in package.iter(WIX + 'ComponentRef')]
                rules = list(package.iter(FIREWALL + 'FirewallException'))
                self.assertEqual(len(rules), 1 if enabled else 0)
                self.assertEqual(references.count('NetdataHAPluginFirewall'), 1 if enabled else 0)
                rendered[enabled] = package
        package = rendered[True]
        rule = next(package.iter(FIREWALL + 'FirewallException')).attrib
        # Every protocol and port: the plugin listens on UDP and TCP of the port a group chooses.
        for attribute in ('Protocol', 'Port', 'Outbound', 'Action', 'Enabled'):
            self.assertNotIn(attribute, rule)
        self.assertEqual((rule['Scope'], rule['Profile']), ('any', 'all'))
        # A host whose firewall service is not running must still install, update and remove the Agent.
        self.assertEqual(rule['IgnoreFailure'], 'yes')
        component = next(element for element in package.iter(WIX + 'Component')
                         if element.find(FIREWALL + 'FirewallException') is not None)
        self.assertIn(component.get('Id'), [element.get('Id') for element in package.iter(WIX + 'ComponentRef')])
        # The rule names the installed program: its directory property plus the path the plugin installs to.
        parents = {child: parent for parent in package.iter() for child in parent}
        directory = next(element for element in package.iter(WIX + 'Directory')
                         if element.get('Id') == component.get('Directory'))
        names = []
        while directory.tag == WIX + 'Directory':
            names.insert(0, directory.get('Name'))
            directory = parents[directory]
        prefix = '[' + component.get('Directory') + ']'
        self.assertTrue(rule['Program'].startswith(prefix))
        program = '/'.join(names[1:]) + '/' + rule['Program'][len(prefix):].replace('\\', '/')
        self.assertEqual(program, PLUGIN + '.exe')
        for script in ('install-dependencies.ps1', 'msi-extension.bat', 'wix-installer.sh', 'package.ps1'):
            with self.subTest(script=script):
                self.assertIn('WixToolset.Firewall.wixext', (ROOT / 'packaging/windows' / script).read_text())

    def test_rpm_payload_waits_for_the_netdata_account(self):
        for distro, version, predep in (('centos', '9', True), ('fedora', '43', False),
                                        ('opensuse-leap', '15.6', False)):
            with self.subTest(distro=distro, version=version):
                build = self.configure('Linux', '-DNETDATA_PACKAGE_KIND=rpm',
                                       os_release=f'ID={distro}\nVERSION_ID={version}\n')
                config = (build / 'CPackConfig.cmake').read_text()
                dependency = 'set(CPACK_RPM_PLUGIN-HA_PACKAGE_REQUIRES_PRE "netdata-user >= 1.2.3")'
                self.assertEqual(dependency in config, predep)


class HAInstallTests(unittest.TestCase):
    def test_stock_alerts_install_with_the_agent(self):
        self.assertTrue((ROOT / 'src/health/health.d/ha.conf').is_file())
        module = (MODULES / 'NetdataSystemFiles.cmake').read_text()
        glob = module.index('file(GLOB_RECURSE HEALTH_CONF_FILES "src/health/health.d/*.conf")')
        rule = module[glob:module.index(')', module.index('install(', glob)) + 1]
        self.assertIn('COMPONENT netdata', rule)
        self.assertNotIn('health.d', (MODULES / 'NetdataPluginHA.cmake').read_text().replace(
            'src/health/health.d/ha.conf', ''))

    def test_source_installer_platform_default_and_overrides(self):
        source = (ROOT / 'netdata-installer.sh').read_text()
        begin = source.index('DONOTSTART=0')
        end = source.index('\ndone', source.index('while [ -n "${1}" ]; do', begin)) + len('\ndone')
        script = 'uname() { printf "%s\\n" "$TEST_PLATFORM"; }\n' + source[begin:end]
        script += '\nprintf "%s\\n" "$ENABLE_HA"\n'
        for platform, options, expected in (('Linux', (), '1'), ('FreeBSD', (), '0'), ('Darwin', (), '0'),
                                            ('Darwin', ('--enable-plugin-ha',), '1'),
                                            ('Linux', ('--disable-plugin-ha',), '0'),
                                            ('Linux', ('--disable-go',), '0'),
                                            ('Linux', ('--disable-go', '--enable-plugin-ha'), '1'),
                                            ('Linux', ('--disable-plugin-go',), '1')):
            with self.subTest(platform=platform, options=options):
                result = subprocess.run(['bash', '-c', script, 'installer-fixture', *options],
                                        capture_output=True, text=True,
                                        env=dict(os.environ, TEST_PLATFORM=platform))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_cmake_option_follows_the_installer_default(self):
        source = (ROOT / 'packaging/installer/functions.sh').read_text()
        begin = source.index('  IS_LINUX=0\n', source.index('prepare_cmake_options() {'))
        line = source.index('  enable_feature PLUGIN_HA ', begin)
        script = ('uname() { printf "%s\\n" "$TEST_PLATFORM"; }\nenable_feature() { printf "%s=%s\\n" "$1" "$2"; }\n'
                  + source[begin:source.index('\n', line) + 1])
        for platform, ha, expected in (('Linux', None, 'PLUGIN_HA=1'), ('Darwin', None, 'PLUGIN_HA=0'),
                                       ('Linux', '0', 'PLUGIN_HA=0'), ('Darwin', '1', 'PLUGIN_HA=1')):
            with self.subTest(platform=platform, ha=ha):
                env = dict(os.environ, TEST_PLATFORM=platform)
                env.pop('ENABLE_HA', None)
                if ha is not None:
                    env['ENABLE_HA'] = ha
                result = subprocess.run(['bash', '-c', script], capture_output=True, text=True, env=env)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines()[-1], expected)

    def test_coverity_scan_leaves_the_go_plugin_out(self):
        source = (ROOT / 'packaging/utils/coverity-scan.sh').read_text()
        call = source.index('  prepare_cmake_options\n')
        self.assertIn('  ENABLE_HA=0\n', source[source.rindex('ENABLE_GO=0', 0, call):call])

    def test_static_installer_assigns_group_only_mode(self):
        source = (ROOT / 'packaging/makeself/install-or-update.sh').read_text()
        begin = source.index('progress "changing plugins ownership and permissions"')
        loop = source.index('for x in otel-plugin', begin)
        end = source.index('\ndone\n', loop) + len('\ndone\n')
        prefix = ('progress() { :; }\nwarning() { printf "warning\\n"; }\nNETDATA_GROUP=netdata\n'
                  'run() { printf "%s\\n" "$*"; }\n')
        with tempfile.TemporaryDirectory(prefix='netdata-ha-static-') as temporary:
            (Path(temporary) / PLUGIN).parent.mkdir(parents=True)
            (Path(temporary) / PLUGIN).touch()
            for name, path in (('setcap', command_stubs(self, 'setcap')), ('no setcap', command_stubs(self))):
                with self.subTest(case=name):
                    result = subprocess.run(['/bin/bash', '-c', prefix + source[begin:end]],
                                            cwd=temporary, capture_output=True, text=True,
                                            env=dict(PATH=str(path)))
                    self.assertEqual(result.returncode, 0, result.stderr)
                    operations = [line for line in result.stdout.splitlines() if line.endswith(' ' + PLUGIN)]
                    self.assertEqual(operations, [f'chown root:netdata {PLUGIN}', f'chmod 0750 {PLUGIN}'])

    def test_debian_postinst_assigns_group_only_mode(self):
        script = str(ROOT / 'packaging/cmake/pkg-files/deb/plugin-ha/postinst')
        commands = command_stubs(self, 'chown', 'chmod', 'setcap')
        env = dict(os.environ, PATH=str(commands) + ':' + os.environ['PATH'])
        result = subprocess.run(['sh', script, 'configure'], capture_output=True, text=True, env=env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines(), [f'chown root:netdata /{PLUGIN}', f'chmod 0750 /{PLUGIN}'])
        result = subprocess.run(['sh', script, 'remove'], capture_output=True, text=True, env=env)
        self.assertEqual((result.returncode, result.stdout), (0, ''))

    def test_runtime_check_requires_ha_plugin(self):
        source = (ROOT / 'packaging/runtime-check.sh').read_text()
        checks = source[source.index('NETDATA_LIBEXEC_PARTS="'):]
        parts = list(filter(None, checks.split('"', 2)[1].splitlines()))
        self.assertIn('plugins.d/ha.plugin', parts)
        script = 'check_systemd_capability_bounding_set() { return 0; }\n' + checks
        with tempfile.TemporaryDirectory(prefix='netdata-ha-runtime-check-') as temporary:
            root = Path(temporary)
            # wmi.plugin and ipmi.plugin have mode checks of their own, covered by their delivery tests.
            for part in parts:
                if part in ('plugins.d/ipmi.plugin', 'plugins.d/wmi.plugin'):
                    continue
                binary = root / part
                binary.parent.mkdir(parents=True, exist_ok=True)
                binary.touch()
                binary.chmod(0o755)
            env = dict(os.environ, NETDATA_LIBEXEC_PREFIX=str(root),
                       NETDATA_SKIP_LIBEXEC_PARTS='freeipmi|xenstat|cups|ipmi|wmi')
            result = subprocess.run(['sh', '-c', script], capture_output=True, text=True, env=env)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            (root / 'plugins.d/ha.plugin').unlink()
            result = subprocess.run(['sh', '-c', script], capture_output=True, text=True, env=env)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertIn(str(root / 'plugins.d/ha.plugin') + ' is missing', result.stdout)

    def test_docker_image_ships_the_plugin_without_setuid(self):
        source = (ROOT / 'packaging/docker/Dockerfile').read_text()
        # Every plugin gets 0755 in the image; only the listed ones are made setuid.
        self.assertIn('chmod 0755 /app/usr/libexec/netdata/plugins.d/*.plugin', source)
        start = 0
        for _ in range(2):
            begin = source.index('for name in cgroup-network', start)
            start = source.index('done', begin)
            self.assertNotIn('ha.plugin', source[begin:start])
        self.assertNotIn('--disable-plugin-ha', source)


if __name__ == '__main__':
    unittest.main()
