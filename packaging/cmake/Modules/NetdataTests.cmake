# SPDX-License-Identifier: GPL-3.0-or-later
# Test executables. None is installed or registered with CTest - the project
# defines no add_test() - but they are NOT all orphans: the topology container
# tests workflow (.github/workflows/topology-container-tests.yml) builds selected
# targets by name, including tests defined beside their plugins.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.
#
# Built on demand: all but cgroup-lookup-test are EXCLUDE_FROM_ALL, and that one is behind ENABLE_CGROUPS_LOOKUP_TEST_CLIENT, off by default.

include_guard()

if(ENABLE_CGROUPS_LOOKUP_TEST_CLIENT)
    add_executable(cgroup-lookup-test src/collectors/cgroups.plugin/cgroup-lookup-test/cgroup-lookup-test.c)
    target_link_libraries(cgroup-lookup-test libnetdata)
endif()

if(OS_LINUX)
    if(ENABLE_PLUGIN_EBPF_DEV AND (CPU_X86_64 OR CPU_ARM64))
        add_executable(ebpf-percpu-array-test EXCLUDE_FROM_ALL
                src/go/plugin/ebpf/tests/test_percpu_array.c)
        target_include_directories(ebpf-percpu-array-test PRIVATE "${EBPF_DEV_PROBE_DIR}")
        netdata_add_libbpf_to_target(ebpf-percpu-array-test)
        add_dependencies(ebpf-percpu-array-test ebpf-dev-plugin)

        add_executable(ebpf-reader-cleanup-test EXCLUDE_FROM_ALL
                src/go/plugin/ebpf/tests/test_reader_cleanup.c
                src/go/plugin/ebpf/internal/cachestat/reader_libbpf.c
                src/go/plugin/ebpf/internal/dcstat/reader_libbpf.c
                src/go/plugin/ebpf/internal/fd/reader_libbpf.c)
        target_include_directories(ebpf-reader-cleanup-test PRIVATE "${EBPF_DEV_PROBE_DIR}")
        target_link_options(ebpf-reader-cleanup-test PRIVATE -Wl,--wrap=bpf_object__open_mem -Wl,--wrap=bpf_program__attach_kprobe)
        netdata_add_libbpf_to_target(ebpf-reader-cleanup-test)
        add_dependencies(ebpf-reader-cleanup-test ebpf-dev-plugin)
    endif()

    set(JVM_TEST_DIR src/collectors/apps.plugin/tests/jvm)
    add_executable(apps-jvm-perfdata-test EXCLUDE_FROM_ALL
            ${JVM_TEST_DIR}/perfdata.c ${JVM_DIR}/perfdata.c)

    add_executable(apps-jvm-snapshot-test EXCLUDE_FROM_ALL
            ${JVM_TEST_DIR}/snapshot.c ${JVM_SNAPSHOT_SOURCES} ${JVM_DIR}/perfdata.c)
    target_link_libraries(apps-jvm-snapshot-test PRIVATE pthread)

    if(TARGET apps.plugin)
        add_executable(apps-jvm-source-test EXCLUDE_FROM_ALL
                ${JVM_TEST_DIR}/source.c ${JVM_ACQUISITION_SOURCES})
        target_link_libraries(apps-jvm-source-test PRIVATE pthread)
        # Exercise the real call boundaries even when the rest of the build uses LTO.
        set_target_properties(apps-jvm-source-test PROPERTIES INTERPROCEDURAL_OPTIMIZATION FALSE)
        target_link_options(apps-jvm-source-test PRIVATE
                -Wl,--wrap=recv -Wl,--wrap=waitpid -Wl,--wrap=jvm_send_job -Wl,--wrap=recvmsg)
        add_dependencies(apps-jvm-source-test apps-jvm-reader)

        foreach(jvm_test IN ITEMS discovery publication)
            add_executable(apps-jvm-${jvm_test}-test EXCLUDE_FROM_ALL
                    ${JVM_TEST_DIR}/${jvm_test}.c ${JVM_SNAPSHOT_SOURCES} ${JVM_DIR}/identity.c)
            target_compile_definitions(apps-jvm-${jvm_test}-test PRIVATE NETDATA_APPS_JVM)
            target_link_libraries(apps-jvm-${jvm_test}-test libnetdata)
        endforeach()
        target_sources(apps-jvm-discovery-test PRIVATE ${JVM_DIR}/launch.c)

        add_executable(apps-jvm-acquisition-test EXCLUDE_FROM_ALL
                ${JVM_TEST_DIR}/observe.c ${APPS_PLUGIN_FILES} ${JVM_PLUGIN_SOURCES})
        target_compile_definitions(apps-jvm-acquisition-test PRIVATE NETDATA_APPS_JVM NETDATA_JVM_TEST_OBSERVER)
        target_link_libraries(apps-jvm-acquisition-test libnetdata "$<$<BOOL:${CAP_FOUND}>:PkgConfig::CAP>")
        add_dependencies(apps-jvm-acquisition-test apps-jvm-reader)
    endif()

    foreach(apps_test IN ITEMS stat identity ebpfgo-fd)
        string(REPLACE "-" "_" apps_source "${apps_test}")
        add_executable(apps-${apps_test}-test EXCLUDE_FROM_ALL
                src/collectors/apps.plugin/tests/test_apps_${apps_source}.c)
        target_compile_options(apps-${apps_test}-test PRIVATE -ffunction-sections -fdata-sections)
        target_link_options(apps-${apps_test}-test PRIVATE -Wl,--no-export-dynamic -Wl,--gc-sections)
        # apps_plugin.c (included by the identity test) calls libcap when HAVE_CAPABILITY is set.
        target_link_libraries(apps-${apps_test}-test libnetdata "$<$<BOOL:${CAP_FOUND}>:PkgConfig::CAP>")
    endforeach()

    target_sources(apps-stat-test PRIVATE ${JVM_DIR}/launch.c)

    add_executable(cgroup-name-config-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_name_config.c
            src/collectors/cgroups.plugin/cgroup-name-config.c)

    add_executable(ipc-latency-histogram-test EXCLUDE_FROM_ALL
            src/collectors/collectors-ipc/tests/test_ipc_latency_histogram.c)
    target_link_libraries(ipc-latency-histogram-test libnetdata)

    add_executable(cgroup-ebpfgo-fd-rate-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_fd_rate.c)
    target_link_libraries(cgroup-ebpfgo-fd-rate-test libnetdata)

    add_executable(cgroup-ebpfgo-socket-bandwidth-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_socket_bandwidth.c
            src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c
            src/collectors/cgroups.plugin/cgroup_ebpfgo_shared_memory.c
            src/collectors/collectors-ipc/ebpfgo_shared_memory.c)
    # Preserve the calls the fixture wraps for private IPC and a controlled clock.
    set_property(TARGET cgroup-ebpfgo-socket-bandwidth-test PROPERTY INTERPROCEDURAL_OPTIMIZATION FALSE)
    target_compile_options(cgroup-ebpfgo-socket-bandwidth-test PRIVATE -ffunction-sections -fdata-sections)
    target_link_options(cgroup-ebpfgo-socket-bandwidth-test PRIVATE
            -Wl,--no-export-dynamic -Wl,--gc-sections
            -Wl,--wrap=netdata_ebpfgo_shared_pid_memory_refresh -Wl,--wrap=now_monotonic_high_precision_usec)
    target_link_libraries(cgroup-ebpfgo-socket-bandwidth-test libnetdata)

    add_executable(cgroup-ebpfgo-cachestat-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_cachestat.c
            src/collectors/cgroups.plugin/cgroup_ebpfgo_cachestat.c)
    target_link_libraries(cgroup-ebpfgo-cachestat-test libnetdata)

    add_executable(cgroup-ebpfgo-dcstat-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_dcstat.c
            src/collectors/cgroups.plugin/cgroup_ebpfgo_dcstat.c)
    target_link_libraries(cgroup-ebpfgo-dcstat-test libnetdata)

    add_executable(cgroup-orchestrator-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_orchestrator.c
            src/collectors/cgroups.plugin/cgroup-orchestrator.c)
    target_compile_definitions(cgroup-orchestrator-test PRIVATE NETDATA_INTERNAL_CHECKS=1)
    target_link_libraries(cgroup-orchestrator-test libnetdata)

    # The label-parser test links the real src/database/rrdlabels.c against a
    # small set of stubs (test_cgroups_plugin_stubs.c) so it stays self-contained
    # while still validating production parsing behavior. Plain C, no test
    # framework; the target is EXCLUDE_FROM_ALL so it is built only on demand.
    add_executable(cgroups-plugin-labels-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroups_plugin.c
            src/collectors/cgroups.plugin/tests/test_cgroups_plugin_stubs.c
            src/collectors/cgroups.plugin/cgroup-name-labels.c
            src/database/rrdlabels.c
            src/database/rrdlabels-aggregated.c
            src/database/pattern-array.c)
    target_link_libraries(cgroups-plugin-labels-test libnetdata)

    add_executable(apps-cgroups-path-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_cgroups_path.c
            src/collectors/common-cgroups/cgroup-path.c
            src/collectors/apps.plugin/apps-cgroups-path.c)
    target_link_libraries(apps-cgroups-path-test libnetdata)

    add_executable(apps-cgroups-enrichment-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_cgroups_enrichment.c
            src/collectors/common-cgroups/cgroup-path.c
            src/collectors/common-cgroups/cgroup-topology-rules.c)
    target_link_libraries(apps-cgroups-enrichment-test libnetdata)

    add_executable(cgroup-topology-rules-test EXCLUDE_FROM_ALL
            src/collectors/common-cgroups/tests/test_cgroup_topology_rules.c
            src/collectors/common-cgroups/cgroup-path.c
            src/collectors/common-cgroups/cgroup-topology-rules.c)
    target_link_libraries(cgroup-topology-rules-test libnetdata)

    add_executable(apps-lookup-protocol-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_lookup_protocol.c)
    target_link_libraries(apps-lookup-protocol-test libnetdata)

    add_executable(apps-lookup-netipc-lock-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_lookup_netipc_lock.c)
    target_link_libraries(apps-lookup-netipc-lock-test libnetdata)

    add_executable(apps-cachestat-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_cachestat.c
            src/collectors/apps.plugin/apps_ebpf_shared_memory.c)
    target_link_libraries(apps-cachestat-test libnetdata)

    add_executable(apps-target-lifecycle-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_target_lifecycle.c)
    target_link_libraries(apps-target-lifecycle-test libnetdata)

    add_executable(apps-cgroups-lookup-client-abort-test EXCLUDE_FROM_ALL
            src/collectors/apps.plugin/tests/test_apps_cgroups_lookup_client_abort.c)
    target_link_libraries(apps-cgroups-lookup-client-abort-test libnetdata)
endif()

add_executable(stream-receiver-hops-test EXCLUDE_FROM_ALL
        src/streaming/tests/stream-handshake-hops-test.c)
target_link_libraries(stream-receiver-hops-test libnetdata)

add_executable(stream-replay-endpoints-test EXCLUDE_FROM_ALL
        src/streaming/tests/stream-replay-endpoints-test.c)
target_link_libraries(stream-replay-endpoints-test libnetdata)

# POSIX ownership semantics only: on Windows os_run_dir_is_safe() short-circuits
# to true once past the symlink, directory and access checks (Cygwin has no uid 0
# and no sticky bit), so the ownership and parent-trust refusal cases here would
# fail by design.
if(NOT OS_WINDOWS)
        add_executable(run-dir-safety-test EXCLUDE_FROM_ALL
                src/libnetdata/os/tests/run-dir-safety-test.c)
        target_link_libraries(run-dir-safety-test libnetdata)
endif()

if(OS_LINUX)
        add_executable(http-auth-bearer-test EXCLUDE_FROM_ALL
                src/web/api/tests/http-auth-bearer-test.c)
        target_compile_options(http-auth-bearer-test PRIVATE -ffunction-sections -fdata-sections)
        target_link_options(http-auth-bearer-test PRIVATE -Wl,--no-export-dynamic -Wl,--gc-sections)
        target_link_libraries(http-auth-bearer-test libnetdata)

        add_executable(api-v2-bearer-protection-test EXCLUDE_FROM_ALL
                src/web/api/tests/api-v2-bearer-protection-test.c)
        target_compile_options(api-v2-bearer-protection-test PRIVATE -ffunction-sections -fdata-sections)
        target_link_options(api-v2-bearer-protection-test PRIVATE -Wl,--no-export-dynamic -Wl,--gc-sections)
        target_link_libraries(api-v2-bearer-protection-test libnetdata)

        add_executable(api-v3-settings-test EXCLUDE_FROM_ALL
                src/web/api/tests/api-v3-settings-test.c)
        target_compile_options(api-v3-settings-test PRIVATE -ffunction-sections -fdata-sections)
        target_link_options(api-v3-settings-test PRIVATE -Wl,--no-export-dynamic -Wl,--gc-sections)
        target_link_libraries(api-v3-settings-test libnetdata)
endif()

if(ENABLE_CGROUPS_LOOKUP_SERVER)
    add_executable(cgroup-lookup-netipc-test EXCLUDE_FROM_ALL
            src/collectors/cgroups.plugin/tests/test_cgroup_lookup_netipc.c
            src/collectors/cgroups.plugin/cgroup-lookup-netipc.c
            src/collectors/cgroups.plugin/cgroup-lookup-resolver.c
            src/collectors/cgroups.plugin/cgroup-snapshot-store.c
            src/collectors/common-cgroups/cgroup-path.c
            src/collectors/cgroups.plugin/cgroup-orchestrator.c)
    target_compile_definitions(cgroup-lookup-netipc-test PRIVATE NETDATA_INTERNAL_CHECKS=1)
    target_link_libraries(cgroup-lookup-netipc-test libnetdata)
endif()
