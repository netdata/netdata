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
set(PLUGINS_DEST usr/libexec/netdata/plugins.d)
set(LIBCONFIG_DEST usr/lib/netdata/conf.d)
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
