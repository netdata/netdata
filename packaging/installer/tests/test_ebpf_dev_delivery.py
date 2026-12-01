#!/usr/bin/env python3
"""Verify when the development host is built and staged, independently of the shipped eBPF plugins."""
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'


@unittest.skipUnless(shutil.which('cmake'), 'CMake is required')
class EbpfDevDeliveryTest(unittest.TestCase):
    def test_dev_host_alone_requires_go(self):
        result = subprocess.run(['cmake', f'-DCMAKE_MODULE_PATH={MODULES}', '-DENABLE_PLUGIN_EBPF_DEV=ON',
                                 '-DCMAKE_DISABLE_FIND_PACKAGE_Go=ON', '-P', str(MODULES / 'NetdataGo.cmake')],
                                cwd=ROOT, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('CMAKE_DISABLE_FIND_PACKAGE_Go', result.stderr)

    def test_installer_checks_platform_before_provisioning_go(self):
        installer = ROOT / 'netdata-installer.sh'
        toolchain = Path('packaging/check-for-go-toolchain.sh')
        with tempfile.TemporaryDirectory() as temp:
            src = Path(temp)
            (src / toolchain).parent.mkdir()
            # Keep the real installer's failure path while preventing any toolchain download.
            (src / toolchain).write_text((ROOT / toolchain).read_text() + '''
ensure_go_toolchain() { GOLANG_FAILURE_REASON='test toolchain unavailable'; return 1; }
''')
            platform_error = '--enable-plugin-ebpf-dev requires a 64-bit Linux userland'
            for system, bits, expected_error in [('Darwin', '64', platform_error), ('Linux', '32', platform_error),
                                                 ('Linux', '64', 'test toolchain unavailable')]:
                with self.subTest(system=system, bits=bits):
                    script = f'''
uname() {{ case "$1" in -s) echo {system} ;; -m) echo x86_64 ;; *) command uname "$@" ;; esac; }}
getconf() {{ case "$1" in LONG_BIT) echo {bits} ;; *) command getconf "$@" ;; esac; }}
. "$0"
'''
                    result = subprocess.run(['sh', '-c', script, str(installer), '--disable-go',
                                             '--enable-plugin-ebpf-dev', '--install-prefix', temp, '--dont-wait',
                                             '--disable-telemetry', '--skip-available-ram-check'],
                                            cwd=src, text=True, capture_output=True)
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn(expected_error, result.stderr)
                    self.assertNotIn('Netdata failed to build for an unknown reason', result.stderr)

    def test_build_and_install_selection(self):
        cases = (
            # platform, pointer bytes, CMake options, expected target and installed payload
            ('Linux', 8, [], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON'], True),
            ('Linux', 4, ['-DENABLE_PLUGIN_EBPF_DEV=ON'], False),
            ('Darwin', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DSTATIC_BUILD=ON'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DNETDATA_PACKAGE_KIND=deb'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DNETDATA_PACKAGE_KIND=msi'], False),
        )
        with tempfile.TemporaryDirectory() as temp:
            src = Path(temp)
            (src / 'src').symlink_to(ROOT / 'src', target_is_directory=True)
            # Only replace compilation. The platform gating, target selection and install rules are production code.
            (src / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.16...3.30)
project(EbpfDevDelivery NONE)
include(NetdataOptions)
include(NetdataInstallLayout)
function(add_go_target target output build_src build_dir)
    if(NOT EXISTS "${CMAKE_SOURCE_DIR}/${build_src}/${build_dir}/main.go")
        message(FATAL_ERROR "missing Go command: ${build_src}/${build_dir}")
    endif()
    add_custom_target(${target})
    file(WRITE "${CMAKE_BINARY_DIR}/${output}" "fixture")
endfunction()
include(NetdataPluginEBPF)
file(GENERATE OUTPUT "${CMAKE_BINARY_DIR}/target-present" CONTENT "$<TARGET_EXISTS:ebpf-dev-plugin>")
''')
            for index, (platform, pointer_bytes, options, enabled) in enumerate(cases):
                with self.subTest(platform=platform, pointer_bytes=pointer_bytes, options=options):
                    build = src / f'build-{index}'
                    stage = build / 'stage'
                    subprocess.run(['cmake', '-S', str(src), '-B', str(build),
                                    f'-DCMAKE_MODULE_PATH={MODULES}', f'-DCMAKE_SYSTEM_NAME={platform}',
                                    f'-DCMAKE_SIZEOF_VOID_P={pointer_bytes}', '-DENABLE_PLUGIN_EBPF=OFF',
                                    *options], check=True, stdout=subprocess.DEVNULL)
                    self.assertEqual((build / 'target-present').read_text(), '1' if enabled else '0')
                    subprocess.run(['cmake', '--install', str(build), '--prefix', str(stage)],
                                   check=True, stdout=subprocess.DEVNULL)
                    binary = Path('usr/libexec/netdata/plugins.d/ebpf-dev.plugin')
                    config = Path('usr/lib/netdata/conf.d/ebpf-dev.conf')
                    self.assertEqual({p.relative_to(stage) for p in stage.rglob('*') if p.is_file()},
                                     {binary, config} if enabled else set())
                    if enabled:
                        self.assertEqual((stage / binary).stat().st_mode & 0o7777, 0o755)


if __name__ == '__main__':
    unittest.main()
