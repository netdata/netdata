# SPDX-License-Identifier: GPL-3.0-or-later
# apps: per-process resource monitoring, with its cgroups and eBPF-lookup sources.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.
#
# Its source list, executable and install rule move together, so nothing here
# takes part in the NETDATA_FILES/LIBNETDATA_FILES composition.

include_guard()

# The decoder and snapshot tests also build with apps.plugin disabled.
if(OS_LINUX)
    set(JVM_DIR src/collectors/apps.plugin/jvm)
    set(JVM_SNAPSHOT_SOURCES ${JVM_DIR}/snapshot.c ${JVM_DIR}/protocol.c)
endif()

if(ENABLE_PLUGIN_APPS)
    set(APPS_PLUGIN_FILES
            src/collectors/apps.plugin/apps_plugin.c
            src/collectors/apps.plugin/apps_plugin.h
            src/collectors/apps.plugin/apps_functions.c
            src/collectors/apps.plugin/apps_targets.c
            src/collectors/apps.plugin/apps_output.c
            src/collectors/apps.plugin/apps_pid_files.c
            src/collectors/apps.plugin/apps_pid.c
            src/collectors/apps.plugin/apps_aggregations.c
            src/collectors/apps.plugin/apps_os_linux.c
            src/collectors/apps.plugin/apps_os_freebsd.c
            src/collectors/apps.plugin/apps_os_macos.c
            src/collectors/apps.plugin/apps_os_windows.c
            src/collectors/apps.plugin/apps_incremental_collection.c
            src/collectors/apps.plugin/apps_os_windows_nt.c
            src/collectors/apps.plugin/apps_pid_match.c
    )

    if(OS_LINUX)
        list(APPEND APPS_PLUGIN_FILES
                src/collectors/collectors-ipc/ebpfgo_shared_memory.h
                src/collectors/collectors-ipc/ebpfgo_shared_memory.c
                src/collectors/apps.plugin/apps_ebpf_shared_memory.c
                src/collectors/common-cgroups/cgroup-path.c
                src/collectors/common-cgroups/cgroup-path.h
                src/collectors/common-cgroups/cgroup-topology-rules.c
                src/collectors/common-cgroups/cgroup-topology-rules.h
                src/collectors/apps.plugin/apps-cgroups-path.c
                src/collectors/apps.plugin/apps-cgroups-path.h
                src/collectors/apps.plugin/apps-cgroups-enrichment.c
                src/collectors/apps.plugin/apps-cgroups-enrichment.h
                src/collectors/apps.plugin/apps-cgroups-lookup-client.c
                src/collectors/apps.plugin/apps-cgroups-lookup-client.h
                src/collectors/apps.plugin/apps-lookup-netipc.c
                src/collectors/apps.plugin/apps-lookup-netipc.h
        )
    endif()

    if(ENABLE_PLUGIN_EBPF_DEV)
        list(APPEND APPS_PLUGIN_FILES src/collectors/apps.plugin/apps-process-scopes.c)
    endif()

    add_executable(apps.plugin ${APPS_PLUGIN_FILES})

    if(OS_LINUX)
        add_executable(apps-jvm-reader
                ${JVM_DIR}/reader.c ${JVM_DIR}/protocol.c ${JVM_DIR}/perfdata.c)
        target_compile_definitions(apps-jvm-reader PRIVATE NETDATA_JVM_READER)
        set(JVM_ACQUISITION_SOURCES
                ${JVM_SNAPSHOT_SOURCES}
                ${JVM_DIR}/supervisor.c
                ${JVM_DIR}/broker.c
                ${JVM_DIR}/source.c)

        set(JVM_PLUGIN_SOURCES
                ${JVM_ACQUISITION_SOURCES}
                ${JVM_DIR}/discovery.c
                ${JVM_DIR}/launch.c
                ${JVM_DIR}/identity.c
                ${JVM_DIR}/publisher.c
                ${JVM_DIR}/function.c)
        target_sources(apps.plugin PRIVATE ${JVM_PLUGIN_SOURCES})
        target_compile_definitions(apps.plugin PRIVATE NETDATA_APPS_JVM NETDATA_JVM_INSTALLED)
        add_dependencies(apps.plugin apps-jvm-reader)
        install(TARGETS apps-jvm-reader
                RUNTIME DESTINATION ${PLUGINS_DEST}
                PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE
                COMPONENT plugin-apps)
    endif()

    target_link_libraries(apps.plugin libnetdata
            "$<$<BOOL:${CAP_FOUND}>:PkgConfig::CAP>"
            "$<$<BOOL:${OS_WINDOWS}>:Version;ntdll>")

    install(TARGETS apps.plugin
            COMPONENT plugin-apps
            DESTINATION ${PLUGINS_DEST})

    install(FILES src/collectors/apps.plugin/apps_groups.conf
            COMPONENT plugin-apps
            DESTINATION ${LIBCONFIG_DEST})

    netdata_add_deb_copyright(plugin-apps netdata-plugin-apps)
endif()
