# SPDX-License-Identifier: GPL-3.0-or-later
# ebpf: eBPF-based collection, its Go companion plugin, and the legacy
# programs.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.
#
# Both source lists live here rather than in the shared
# NetdataSourceLists.cmake, so the plugin's whole definition is in one place,
# and both sit above the guard so they are defined unconditionally.
# INTERCOMMUNICATION_COLLECTORS_FILES has a generic name, but ebpf.plugin is
# its only consumer anywhere in the tree; keeping it here asserts that stays
# true. Move it back out if a second target ever needs it.
#
# The GLOB_RECURSE for the Go plugin below uses CMAKE_SOURCE_DIR, not
# CMAKE_CURRENT_LIST_DIR, so include() leaves it resolving exactly as before.

include_guard()

set(INTERCOMMUNICATION_COLLECTORS_FILES
        src/collectors/collectors-ipc/ebpf-ipc.c
        src/collectors/collectors-ipc/ebpf-ipc.h
        )

# ebpf.plugin
set(EBPF_PLUGIN_FILES
        src/collectors/ebpf.plugin/ebpf.c
        src/collectors/ebpf.plugin/ebpf.h
        src/collectors/ebpf.plugin/ebpf_disk.c
        src/collectors/ebpf.plugin/ebpf_disk.h
        src/collectors/ebpf.plugin/ebpf_hardirq.c
        src/collectors/ebpf.plugin/ebpf_hardirq.h
        src/collectors/ebpf.plugin/ebpf_mdflush.c
        src/collectors/ebpf.plugin/ebpf_mdflush.h
        src/collectors/ebpf.plugin/ebpf_mount.c
        src/collectors/ebpf.plugin/ebpf_mount.h
        src/collectors/ebpf.plugin/ebpf_filesystem.c
        src/collectors/ebpf.plugin/ebpf_filesystem.h
        src/collectors/ebpf.plugin/ebpf_oomkill.c
        src/collectors/ebpf.plugin/ebpf_oomkill.h
        src/collectors/ebpf.plugin/ebpf_process.c
        src/collectors/ebpf.plugin/ebpf_process.h
        src/collectors/ebpf.plugin/ebpf_shm.c
        src/collectors/ebpf.plugin/ebpf_shm.h
        src/collectors/ebpf.plugin/ebpf_softirq.c
        src/collectors/ebpf.plugin/ebpf_softirq.h
        src/collectors/ebpf.plugin/ebpf_sync.c
        src/collectors/ebpf.plugin/ebpf_sync.h
        src/collectors/ebpf.plugin/ebpf_swap.c
        src/collectors/ebpf.plugin/ebpf_swap.h
        src/collectors/ebpf.plugin/ebpf_vfs.c
        src/collectors/ebpf.plugin/ebpf_vfs.h
        src/collectors/ebpf.plugin/ebpf_apps.c
        src/collectors/ebpf.plugin/ebpf_apps.h
        src/collectors/ebpf.plugin/ebpf_cgroup.c
        src/collectors/ebpf.plugin/ebpf_cgroup.h
        src/collectors/ebpf.plugin/ebpf_unittest.c
        src/collectors/ebpf.plugin/ebpf_unittest.h
         src/collectors/ebpf.plugin/libbpf_api/ebpf.c
         src/collectors/ebpf.plugin/libbpf_api/ebpf.h
         src/collectors/ebpf.plugin/libbpf_api/ebpf_library.c
         src/collectors/ebpf.plugin/libbpf_api/ebpf_library.h
 )

if(ENABLE_PLUGIN_EBPF)
    add_executable(ebpf.plugin ${EBPF_PLUGIN_FILES} ${INTERCOMMUNICATION_COLLECTORS_FILES})
    target_link_libraries(ebpf.plugin libnetdata)

    netdata_add_libbpf_to_target(ebpf.plugin)
    netdata_add_ebpf_co_re_to_target(ebpf.plugin)

    install(TARGETS ebpf.plugin
            PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE SETUID
            COMPONENT plugin-ebpf
            DESTINATION ${PLUGINS_DEST})

    # Keep fixed workspace and module files out of the recursive glob so CMake
    # does not scan their parent trees on every build.
    file(GLOB_RECURSE EBPF_GO_PLUGIN_FILES CONFIGURE_DEPENDS
            "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin/*.go"
            "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin/*.c"
            "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin/*.h"
            "${CMAKE_SOURCE_DIR}/src/go/pkg/netdataapi/*.go")
    # go.work is optional; watch its exact path so appearance or removal regenerates the graph.
    file(GLOB EBPF_GO_WORKSPACE_FILE CONFIGURE_DEPENDS LIST_DIRECTORIES false
            "${CMAKE_SOURCE_DIR}/go.work")
    list(APPEND EBPF_GO_PLUGIN_FILES
            ${EBPF_GO_WORKSPACE_FILE}
            "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin/go.mod"
            "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin/go.sum"
            "${CMAKE_SOURCE_DIR}/src/go/go.mod"
            "${CMAKE_SOURCE_DIR}/src/go/go.sum")

    set(EBPF_GO_LIBBPF_LIB_DIR lib)
    if(CMAKE_SYSTEM_PROCESSOR MATCHES "(x86_64)|(amd64)")
        set(EBPF_GO_LIBBPF_LIB_DIR lib64)
    endif()

    set(EBPF_GO_CGO_CFLAGS "")
    foreach(include_dir IN LISTS NETDATA_LIBBPF_INCLUDE_DIRECTORIES)
        string(APPEND EBPF_GO_CGO_CFLAGS " -I${include_dir}")
    endforeach()
    string(APPEND EBPF_GO_CGO_CFLAGS " -I${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin")
    string(APPEND EBPF_GO_CGO_CFLAGS " -I${ebpf-co-re_SOURCE_DIR}")
    string(STRIP "${EBPF_GO_CGO_CFLAGS}" EBPF_GO_CGO_CFLAGS)
    set(EBPF_GO_LDFLAGS
            "-X 'main.netdataPluginsDir=${PLUGINS_DIR}' -X 'main.netdataUserConfigDir=${CONFIG_DIR}' -X 'main.netdataStockConfigDir=${LIBCONFIG_DIR}'")
    if(STATIC_BUILD)
        # go build does not see CMAKE_EXE_LINKER_FLAGS: ask its external linker for a static
        # binary, and link libelf with its private dependencies (zstd in the static builder).
        list(JOIN ELF_STATIC_LDFLAGS " " EBPF_GO_ELF_LDFLAGS)
        set(EBPF_GO_CGO_LDFLAGS
                "-L${libbpf_SOURCE_DIR}/usr/${EBPF_GO_LIBBPF_LIB_DIR} -lbpf ${EBPF_GO_ELF_LDFLAGS} -lz")
        string(APPEND EBPF_GO_LDFLAGS " -linkmode=external -extldflags=-static")
    else()
        set(EBPF_GO_CGO_LDFLAGS
                "-L${libbpf_SOURCE_DIR}/usr/${EBPF_GO_LIBBPF_LIB_DIR} -lbpf -lelf -lz")
    endif()
    if(HAVE_LIBRT)
        string(APPEND EBPF_GO_CGO_LDFLAGS " -lrt")
    endif()

    if(ENABLE_PLUGIN_EBPF_GO)
        add_custom_command(
                OUTPUT "${CMAKE_BINARY_DIR}/ebpf-go.plugin"
                COMMAND "${CMAKE_COMMAND}" -E env
                        GOROOT=${GO_ROOT}
                        CGO_ENABLED=1
                        CGO_CFLAGS=${EBPF_GO_CGO_CFLAGS}
                        CGO_LDFLAGS=${EBPF_GO_CGO_LDFLAGS}
                        GOPROXY=https://proxy.golang.org,direct
                        "${GO_EXECUTABLE}" build -buildvcs=false
                        -ldflags "${EBPF_GO_LDFLAGS}"
                        -tags netdata_ebpf_libbpf
                        -o "${CMAKE_BINARY_DIR}/ebpf-go.plugin"
                        "."
                DEPENDS ${EBPF_GO_PLUGIN_FILES}
                COMMENT "Building Go eBPF plugin ebpf-go.plugin"
                WORKING_DIRECTORY "${CMAKE_SOURCE_DIR}/src/collectors/ebpf.plugin/ebpfgo.plugin"
                VERBATIM)

        add_custom_target(ebpf-go-plugin ALL
                DEPENDS "${CMAKE_BINARY_DIR}/ebpf-go.plugin")

        if(TARGET libbpf)
            add_dependencies(ebpf-go-plugin libbpf)
        endif()
        add_dependencies(ebpf-go-plugin ebpf-co-re)
        install(FILES "${CMAKE_BINARY_DIR}/ebpf-go.plugin"
                PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE SETUID
                COMPONENT plugin-ebpf
                DESTINATION ${PLUGINS_DEST})
    endif()

    install(FILES
            src/collectors/ebpf.plugin/ebpf.d.conf
            COMPONENT plugin-ebpf
            DESTINATION ${LIBCONFIG_DEST})

    install(FILES
            src/collectors/ebpf.plugin/ebpf.d/cachestat.conf
            src/collectors/ebpf.plugin/ebpf.d/dcstat.conf
            src/collectors/ebpf.plugin/ebpf.d/disk.conf
            src/collectors/ebpf.plugin/ebpf.d/ebpf_kernel_reject_list.txt
            src/collectors/ebpf.plugin/ebpf.d/fd.conf
            src/collectors/ebpf.plugin/ebpf.d/filesystem.conf
            src/collectors/ebpf.plugin/ebpf.d/hardirq.conf
            src/collectors/ebpf.plugin/ebpf.d/dns.conf
            src/collectors/ebpf.plugin/ebpf.d/mdflush.conf
            src/collectors/ebpf.plugin/ebpf.d/mount.conf
            src/collectors/ebpf.plugin/ebpf.d/oomkill.conf
            src/collectors/ebpf.plugin/ebpf.d/process.conf
            src/collectors/ebpf.plugin/ebpf.d/shm.conf
            src/collectors/ebpf.plugin/ebpf.d/socket.conf
            src/collectors/ebpf.plugin/ebpf.d/softirq.conf
            src/collectors/ebpf.plugin/ebpf.d/swap.conf
            src/collectors/ebpf.plugin/ebpf.d/sync.conf
            src/collectors/ebpf.plugin/ebpf.d/vfs.conf
            COMPONENT plugin-ebpf
            DESTINATION ${LIBCONFIG_DEST}/ebpf.d)

    netdata_add_deb_copyright(plugin-ebpf netdata-plugin-ebpf)

    if(ENABLE_LEGACY_EBPF_PROGRAMS)
        netdata_install_legacy_ebpf_code()
    endif()
endif()

if(ENABLE_PLUGIN_EBPF_DEV)
    get_target_property(EBPF_DEV_LIBBPF libbpf_library IMPORTED_LOCATION)
    set(EBPF_DEV_NATIVE_INCLUDE_DIRS "${NETDATA_LIBBPF_INCLUDE_DIRECTORIES}")
    # pkg-config can leave system include directories empty.
    list(FILTER EBPF_DEV_NATIVE_INCLUDE_DIRS EXCLUDE REGEX "^$")
    set(EBPF_DEV_CGO_INCLUDE_DIRS "${EBPF_DEV_NATIVE_INCLUDE_DIRS}")
    set(EBPF_DEV_DEPENDENCIES libbpf)
    set(EBPF_DEV_INCLUDE_FLAGS "")
    if(CPU_X86_64 OR CPU_ARM64)
        if(CPU_X86_64)
            set(EBPF_DEV_BPF_ARCH x86)
            set(EBPF_DEV_GO_ARCH amd64)
        else()
            set(EBPF_DEV_BPF_ARCH arm64)
            set(EBPF_DEV_GO_ARCH arm64)
        endif()
        find_program(EBPF_DEV_CLANG clang)
        if(NOT EBPF_DEV_CLANG)
            message(FATAL_ERROR "The development eBPF plugin requires a BPF-capable clang to build its native probes.")
        endif()
        set(EBPF_DEV_PROBE_DIR "${CMAKE_BINARY_DIR}/ebpf-dev-probes")
        set(EBPF_DEV_PROBES cachestat dcstat disk dns fd filesystem irq mdflush oomkill process shm socket swap syscalls tcpaccept tcpoutcome tcpretransmit vfs)
        foreach(probe IN LISTS EBPF_DEV_PROBES)
            list(APPEND EBPF_DEV_PROBE_OUTPUTS "${EBPF_DEV_PROBE_DIR}/${probe}.bpf.o" "${EBPF_DEV_PROBE_DIR}/netdata_${probe}.elf.h")
        endforeach()
        list(PREPEND EBPF_DEV_CGO_INCLUDE_DIRS "${EBPF_DEV_PROBE_DIR}")
    else()
        list(APPEND EBPF_DEV_CGO_INCLUDE_DIRS "${ebpf-co-re_SOURCE_DIR}")
        list(APPEND EBPF_DEV_DEPENDENCIES ebpf-co-re)
    endif()
    foreach(dir IN LISTS EBPF_DEV_CGO_INCLUDE_DIRS)
        string(APPEND EBPF_DEV_INCLUDE_FLAGS " '-I${dir}'")
    endforeach()
    list(JOIN ELF_LDFLAGS " " EBPF_DEV_ELF_FLAGS)
    list(JOIN ZLIB_LDFLAGS " " EBPF_DEV_ZLIB_FLAGS)
    set(EBPF_DEV_RT_FLAGS "")
    if(HAVE_LIBRT)
        set(EBPF_DEV_RT_FLAGS "-lrt")
    endif()
    configure_file(packaging/cmake/build-ebpf-dev.cmake.in build-ebpf-dev.cmake @ONLY)
    # Go tracks the command's actual Go, C, header and embedded inputs.
    add_custom_target(ebpf-dev-plugin ALL
            COMMAND "${CMAKE_COMMAND}" -P "${CMAKE_BINARY_DIR}/build-ebpf-dev.cmake"
            BYPRODUCTS "${CMAKE_BINARY_DIR}/ebpf-dev.plugin" "${CMAKE_BINARY_DIR}/ebpf-dns-history"
                       ${EBPF_DEV_PROBE_OUTPUTS}
            WORKING_DIRECTORY "${CMAKE_SOURCE_DIR}/src/go"
            VERBATIM)
    add_dependencies(ebpf-dev-plugin ${EBPF_DEV_DEPENDENCIES})
    if(CMAKE_VERSION VERSION_GREATER_EQUAL "4.5")
        set(EBPF_DEV_INSTALL_DEPENDS BUILD_DEPENDS ebpf-dev-plugin)
    endif()
    install(PROGRAMS "${CMAKE_BINARY_DIR}/ebpf-dev.plugin" "${CMAKE_BINARY_DIR}/ebpf-dns-history"
            ${EBPF_DEV_INSTALL_DEPENDS} COMPONENT plugin-ebpf-dev DESTINATION ${PLUGINS_DEST})
    install(FILES src/go/plugin/ebpf/config/ebpf-dev.conf
            COMPONENT plugin-ebpf-dev DESTINATION ${LIBCONFIG_DEST})
    install(DIRECTORY src/go/plugin/ebpf/config/health.d
            COMPONENT plugin-ebpf-dev DESTINATION ${LIBCONFIG_DEST}
            FILES_MATCHING PATTERN "*.conf")
endif()
