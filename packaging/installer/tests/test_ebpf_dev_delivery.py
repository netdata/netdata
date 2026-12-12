#!/usr/bin/env python3
"""Verify when the development host is built and staged, independently of the shipped eBPF plugins."""
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
MODULES = ROOT / 'packaging/cmake/Modules'
PLUGINS = Path('usr/libexec/netdata/plugins.d')
DEV_PLUGIN = PLUGINS / 'ebpf-dev.plugin'
HISTORY_HELPER = PLUGINS / 'ebpf-dns-history'


def plugin_permissions():
    installer = (ROOT / 'netdata-installer.sh').read_text()
    start = installer.index('# --- plugins ----')
    end = installer.index('[ -n "${GITHUB_ACTIONS}" ]', start)
    return installer[start:end]


class EbpfDevPermissionsTest(unittest.TestCase):
    def test_only_explicit_root_install_grants_dev_capabilities(self):
        # Exercise the installer's permission pass without changing machine privileges.
        script = """
test_uid=$3
id() { echo "$test_uid"; }
get_group() { return 0; }
warning() { :; }
run() { printf '%s\\n' "$*"; }
NETDATA_PREFIX=$1
NETDATA_GROUP=collector
ENABLE_EBPF_DEV=$2
""" + plugin_permissions()
        with tempfile.TemporaryDirectory() as prefix:
            plugin = Path(prefix) / DEV_PLUGIN
            helper = Path(prefix) / HISTORY_HELPER
            plugin.parent.mkdir(parents=True)
            plugin.touch()  # A previous opt-in can leave both binaries in a reused prefix.
            helper.touch()
            for uid, enabled in [('0', '1'), ('0', '0'), ('1000', '1')]:
                with self.subTest(uid=uid, enabled=enabled):
                    result = subprocess.run(['sh', '-ec', script, 'test', prefix, enabled, uid],
                                            capture_output=True, text=True, check=True)
                    commands = result.stdout.splitlines()
                    grants = [line for line in commands if line.startswith('setcap ')]
                    root_opt_in = (uid, enabled) == ('0', '1')
                    expected = [f'setcap cap_net_raw,cap_sys_admin=ep {plugin}'] if root_opt_in else []
                    self.assertEqual(grants, expected)
                    helper_commands = [line for line in commands if line.endswith(f' {helper}')]
                    self.assertEqual(helper_commands,
                                     [f'chown root:collector {helper}', f'chmod 0750 {helper}'] if root_opt_in else [])

    @unittest.skipUnless(sys.platform == 'linux' and os.geteuid() == 0 and shutil.which('setcap')
                         and shutil.which('getcap'), 'Linux root and libcap tools required')
    def test_root_reinstall_clears_stale_helper_capabilities(self):
        script = """
run() { "$@"; }
get_group() { getent group "$1"; }
fatal() { echo "$*" >&2; exit 1; }
NETDATA_PREFIX=$1
NETDATA_LOG_DIR=$1/log
NETDATA_USER=$(id -un)
NETDATA_GROUP=$(id -gn)
ENABLE_EBPF_DEV=$2
""" + plugin_permissions()
        with tempfile.TemporaryDirectory() as prefix:
            plugin = Path(prefix) / DEV_PLUGIN
            helper = Path(prefix) / HISTORY_HELPER
            plugin.parent.mkdir(parents=True)
            (Path(prefix) / 'log').mkdir()
            plugin.touch()
            helper.touch()
            for install, enabled, mode in [('fresh', '1', 0o750), ('reinstall', '1', 0o750), ('disabled', '0', 0o644)]:
                with self.subTest(install=install):
                    if install != 'fresh':
                        helper.chmod(0o6755)
                        grant = subprocess.run(['setcap', 'cap_net_raw=ep', str(helper)],
                                               capture_output=True, text=True)
                        if grant.returncode != 0:
                            self.skipTest('test filesystem cannot set capabilities: ' + grant.stderr.strip())
                    subprocess.run(['sh', '-ec', script, 'test', prefix, enabled], check=True,
                                   capture_output=True, text=True)
                    status = helper.stat()
                    self.assertEqual(status.st_uid, 0)
                    if enabled == '1':
                        self.assertEqual(status.st_gid, os.getegid())
                    self.assertEqual(status.st_mode & 0o7777, mode)
                    self.assertEqual(subprocess.check_output(['getcap', str(helper)], text=True), '')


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
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DCMAKE_SYSTEM_PROCESSOR=aarch64', '-DHAVE_LIBRT=ON'], True),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DCMAKE_SYSTEM_PROCESSOR=riscv64'], True),
            ('Linux', 4, ['-DENABLE_PLUGIN_EBPF_DEV=ON'], False),
            ('Darwin', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DSTATIC_BUILD=ON'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DNETDATA_PACKAGE_KIND=deb'], False),
            ('Linux', 8, ['-DENABLE_PLUGIN_EBPF_DEV=ON', '-DNETDATA_PACKAGE_KIND=msi'], False),
        )
        with tempfile.TemporaryDirectory() as temp:
            src = Path(temp)
            ebpf_dir = Path('src/go/plugin/ebpf')
            probe_names = ('cachestat', 'dcstat', 'disk', 'dns', 'fd', 'filesystem', 'irq', 'mdflush', 'oomkill',
                           'process', 'shm', 'socket', 'swap', 'syscalls', 'tcpaccept', 'tcpoutcome',
                           'tcpretransmit', 'vfs')
            probes = [ebpf_dir / 'bpf' / f'{name}.bpf.c' for name in probe_names]
            probe_inputs = [*probes, ebpf_dir / 'bpf/probe.h', ebpf_dir / 'internal/dcstat/counters.h',
                            ebpf_dir / 'internal/socket/counters.h', ebpf_dir / 'internal/tcpoutcome/counters.h',
                            ebpf_dir / 'internal/tcpaccept/layout.h', ebpf_dir / 'internal/tcpaccept/pair.h',
                            ebpf_dir / 'internal/tcpoutcome/details.h', ebpf_dir / 'bpf/tcp_failures.h',
                            ebpf_dir / 'bpf/tcp_origin.h', ebpf_dir / 'bpf/tcp_cgroup.h',
                            ebpf_dir / 'internal/tcpretransmit/layout.h',
                            ebpf_dir / 'internal/syscalls/counters.h', ebpf_dir / 'internal/irq/layout.h',
                            ebpf_dir / 'internal/mdflush/layout.h', ebpf_dir / 'internal/disk/layout.h',
                            ebpf_dir / 'internal/filesystem/layout.h', ebpf_dir / 'internal/process/counters.h',
                            ebpf_dir / 'bpf/process_identity.h', ebpf_dir / 'bpf/vfs_image_lifetime.h',
                            ebpf_dir / 'bpf/vfs_cgroup_lifetime.h', ebpf_dir / 'internal/shm/counters.h',
                            ebpf_dir / 'internal/swap/counters.h', ebpf_dir / 'internal/vfs/counters.h',
                            ebpf_dir / 'internal/vfs/targets.h', ebpf_dir / 'internal/oomkill/counters.h']
            for probe_input in probe_inputs:
                (src / probe_input).parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT / probe_input, src / probe_input)
            shared_headers = [
                ebpf_dir / 'internal/bpf_object.h',
                ebpf_dir / 'internal/percpu_array.h',
                ebpf_dir / 'internal/tcp_banks.h',
                ebpf_dir / 'internal/latency/buckets.h',
                ebpf_dir / 'internal/pidmap/layout.h',
                ebpf_dir / 'internal/pidmap/maps.h',
                ebpf_dir / 'internal/pidring/maps.h',
                ebpf_dir / 'internal/process/scope_reader.h',
                ebpf_dir / 'internal/posixshm/snapshot_header.h',
            ]
            for header in shared_headers:
                (src / header).parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT / header, src / header)
            config_dir = src / ebpf_dir / 'config'
            shutil.copytree(ROOT / ebpf_dir / 'config', config_dir)
            health_dir = config_dir / 'health.d'
            (health_dir / 'fixture.conf').touch()
            (health_dir / 'ignored.txt').touch()
            stock_config = Path('usr/lib/netdata/conf.d')
            alerts = {stock_config / rule.relative_to(config_dir)
                      for rule in health_dir.rglob('*.conf') if rule.is_file()}
            (src / 'src/go/cmd').symlink_to(ROOT / 'src/go/cmd', target_is_directory=True)
            (src / ebpf_dir / 'cmd').symlink_to(ROOT / ebpf_dir / 'cmd', target_is_directory=True)
            (src / 'packaging').symlink_to(ROOT / 'packaging', target_is_directory=True)
            # Stub compilers to make the chosen architecture and rebuild inputs observable.
            clang = src / 'clang'
            clang.write_text("""#!/usr/bin/env python3
import re
import sys
from pathlib import Path
assert sys.argv[sys.argv.index('-target') + 1] == 'bpfel'
assert '-g' in sys.argv
assert '-I' not in sys.argv
arch = next(arg for arg in sys.argv if arg.startswith('-D__TARGET_ARCH_'))
source_path = Path(sys.argv[sys.argv.index('-c') + 1])
def expand(path, seen):
    seen.add(path.resolve())
    source = path.read_text()
    for header in re.findall(r'^#include "([^"]+)"', source, re.MULTILINE):
        include = path.parent / header
        if include.is_file() and include.resolve() not in seen:
            source += expand(include, seen)
    return source
source = expand(source_path, set())
output = Path(sys.argv[sys.argv.index('-o') + 1])
if '/* fail this compile */' in source:
    output.write_bytes(b'partial output')
    sys.exit(1)
output.write_bytes(b'\\x7fELF\\x00\\xff' + (arch + '\\n' + source).encode())
""")
            clang.chmod(0o755)
            go = src / 'go'
            go.write_text("""#!/usr/bin/env python3
import os, shlex, sys
from pathlib import Path
package = sys.argv[-1]
output = Path(sys.argv[sys.argv.index('-o') + 1])
assert sys.argv[sys.argv.index('-ldflags') + 1] == '-X fixture/buildinfo.PluginsDir=/test/plugins.d'
assert any(Path(package).glob('*.go'))
arch = ' GOARCH=' + os.environ.get('GOARCH', '')
if package == './cmd/ebpfplugin':
    assert output.name == 'ebpf-dev.plugin'
    assert os.environ['CGO_ENABLED'] == '1'
    assert sys.argv[sys.argv.index('-tags') + 1] == 'netdata_ebpf_libbpf'
    assert '-I' not in shlex.split(os.environ['CGO_CFLAGS'])
    output.write_text(os.environ['CGO_CFLAGS'] + ' ' + os.environ['CGO_LDFLAGS'] + arch)
else:
    assert package == './plugin/ebpf/cmd/ebpf-dns-history'
    assert output.name == 'ebpf-dns-history'
    assert os.environ['CGO_ENABLED'] == '0'
    assert '-tags' not in sys.argv
    output.write_text(arch)
""")
            go.chmod(0o755)
            (src / 'CMakeLists.txt').write_text('''cmake_minimum_required(VERSION 3.16...3.30)
project(EbpfDevDelivery NONE)
include(NetdataPlatform)
include(NetdataOptions)
include(NetdataInstallLayout)
if(ENABLE_PLUGIN_EBPF_DEV)
    set(GO_EXECUTABLE "${CMAKE_SOURCE_DIR}/go")
    set(GO_LDFLAGS "-X fixture/buildinfo.PluginsDir=/test/plugins.d")
    set(ebpf-co-re_SOURCE_DIR "${CMAKE_BINARY_DIR}/core")
    set(NETDATA_LIBBPF_INCLUDE_DIRECTORIES "${CMAKE_BINARY_DIR}/libbpf include;;${CMAKE_BINARY_DIR}/libelf;")
    if(NOT (CPU_X86_64 OR CPU_ARM64))
        file(MAKE_DIRECTORY "${ebpf-co-re_SOURCE_DIR}")
        file(WRITE "${ebpf-co-re_SOURCE_DIR}/cachestat.skel.h" "test skeleton")
    endif()
    file(WRITE "${CMAKE_BINARY_DIR}/libbpf.a" "test archive")
    add_custom_target(ebpf-co-re
        COMMAND "${CMAKE_COMMAND}" -E touch "${CMAKE_BINARY_DIR}/core-target-ran")
    add_custom_target(libbpf)
    add_library(libbpf_library STATIC IMPORTED)
    set_property(TARGET libbpf_library PROPERTY IMPORTED_LOCATION "${CMAKE_BINARY_DIR}/libbpf.a")
endif()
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
                                    '-DCMAKE_SYSTEM_PROCESSOR=x86_64', f'-DEBPF_DEV_CLANG={clang}',
                                    *options], check=True, stdout=subprocess.DEVNULL)
                    self.assertEqual((build / 'target-present').read_text(), '1' if enabled else '0')
                    if enabled:
                        def compile_dev():
                            subprocess.run(['cmake', '--build', str(build), '--target', 'ebpf-dev-plugin'],
                                           check=True, stdout=subprocess.DEVNULL)
                            return (build / 'ebpf-dev.plugin').read_text()

                        first_flags = compile_dev()
                        args = shlex.split(first_flags)
                        self.assertEqual('-lrt' in args, '-DHAVE_LIBRT=ON' in options)
                        builds_probes = '-DCMAKE_SYSTEM_PROCESSOR=riscv64' not in options
                        arch = 'arm64' if '-DCMAKE_SYSTEM_PROCESSOR=aarch64' in options else 'x86'
                        core_header = build / 'core/cachestat.skel.h'
                        probe_dir = build / 'ebpf-dev-probes'
                        self.assertEqual(core_header.exists(), not builds_probes)
                        self.assertEqual((build / 'core-target-ran').exists(), not builds_probes)
                        self.assertEqual(f'-I{core_header.parent}' in args, not builds_probes)
                        self.assertEqual(f'-I{probe_dir}' in args, builds_probes)
                        if builds_probes:
                            goarch = 'amd64' if arch == 'x86' else arch
                            self.assertIn(f'GOARCH={goarch}', args)
                        self.assertEqual(shlex.split((build / HISTORY_HELPER.name).read_text()), args[-1:])
                        header_mtimes = {}
                        for probe in probes:
                            name = probe.name.removesuffix('.bpf.c')
                            probe_object = probe_dir / f'{name}.bpf.o'
                            probe_header = probe_dir / f'netdata_{name}.elf.h'
                            self.assertEqual(probe_object.exists(), builds_probes)
                            self.assertEqual(probe_header.exists(), builds_probes)
                            if builds_probes:
                                elf = probe_object.read_bytes()
                                elf_prefix = b'\x7fELF\x00\xff' + f'-D__TARGET_ARCH_{arch}\n'.encode()
                                self.assertTrue(elf.startswith(elf_prefix))
                                header = probe_header.read_text()
                                self.assertIn(f'static const unsigned char netdata_{name}_elf[] '
                                              '__attribute__((aligned(8)))', header)
                                self.assertEqual(bytes.fromhex(''.join(re.findall(r'0x([0-9a-f]{2})', header))), elf)
                                header_mtimes[probe_header] = probe_header.stat().st_mtime_ns
                        self.assertEqual(compile_dev(), first_flags)
                        for probe_header, mtime in header_mtimes.items():
                            self.assertEqual(probe_header.stat().st_mtime_ns, mtime)
                        if builds_probes:
                            core_header.parent.mkdir()
                            core_header.write_text('unused released skeleton')
                            self.assertEqual(compile_dev(), first_flags)

                            source = src / probes[0]
                            original_source = source.read_text()
                            probe_artifacts = {path: path.read_bytes() for path in probe_dir.iterdir()}
                            source.write_text(original_source + '\n/* fail this compile */')
                            failed_build = subprocess.run(
                                ['cmake', '--build', str(build), '--target', 'ebpf-dev-plugin'],
                                capture_output=True, text=True)
                            self.assertNotEqual(failed_build.returncode, 0)
                            self.assertIn('Compiling the cachestat probe', failed_build.stderr)
                            self.assertEqual({path: path.read_bytes() for path in probe_dir.iterdir()},
                                             probe_artifacts)
                            source.write_text(original_source)
                            self.assertEqual(compile_dev(), first_flags)
                        previous_flags = first_flags
                        native_inputs = [build / 'libbpf.a', *(src / h for h in shared_headers)]
                        if builds_probes:
                            native_inputs.extend(src / probe_input for probe_input in probe_inputs)
                        else:
                            native_inputs.append(core_header)
                        for native_input in native_inputs:
                            native_input.write_text(native_input.read_text() + '\n/* updated input */')
                            flags = compile_dev()
                            self.assertNotEqual(previous_flags, flags, native_input)
                            previous_flags = flags
                    subprocess.run(['cmake', '--install', str(build), '--prefix', str(stage)],
                                   check=True, stdout=subprocess.DEVNULL)
                    self.assertEqual({p.relative_to(stage) for p in stage.rglob('*') if p.is_file()},
                                     {DEV_PLUGIN, HISTORY_HELPER, stock_config / 'ebpf-dev.conf', *alerts}
                                     if enabled else set())
                    if enabled:
                        for executable in (DEV_PLUGIN, HISTORY_HELPER):
                            self.assertEqual((stage / executable).stat().st_mode & 0o7777, 0o755)


if __name__ == '__main__':
    unittest.main()
