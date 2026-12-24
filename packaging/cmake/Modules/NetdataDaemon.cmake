# SPDX-License-Identifier: GPL-3.0-or-later
# The netdata daemon: source aggregation, the mqtt library, the ACLK protobuf schemas, the exporters, and the netdata target itself.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

# The daemon's source inventory, and every operation on those lists - the
# conditional list(APPEND ...) calls and the NETDATA_FILES aggregation. A
# component that owns its own build definition keeps its inventory beside it
# instead: a plugin in its NetdataPlugin*.cmake module, libnetdata in
# src/libnetdata/SourceLists.cmake.
include(NetdataSourceLists)

if(ENABLE_SYSTEMD_DBUS)
        list(APPEND DAEMON_FILES ${DAEMON_SYSTEMD_WATCHER_FILES})
endif()

if(ENABLE_ML)
        set(ML_FILES
                ${ML_ENABLED_FILES}
        )

        list(APPEND ML_FILES ${ML_MEMORY_FILES})
        set_source_files_properties(${ML_FILES} PROPERTIES COMPILE_OPTIONS "-Wno-attributes")
else()
        set(ML_FILES
                ${ML_DISABLED_FILES}
        )
endif()

if(ENABLE_DBENGINE)
    list(APPEND RRD_PLUGIN_FILES
            ${RRD_DBENGINE_FILES}
    )
endif()

if(ENABLE_PROMQL)
    # The C functions that the crate netdata-agent calls, and nothing else does. The crate declares them, and their
    # prototypes come from it, so a function that the crate no longer declares is an error.
    set(_nd_agent_crate_files
        src/database/rrdhost-rust.c
        src/database/contexts/rrdcontext-rust.c
        src/database/contexts/rrdcontext-rust-test.c
        src/database/engine/demand-rust.c
        src/database/engine/demand-rust-test.c
        src/database/engine/demand-rust-test.h
    )
    set_source_files_properties(${_nd_agent_crate_files} PROPERTIES COMPILE_OPTIONS "-Werror=missing-prototypes")
    list(APPEND RRD_PLUGIN_FILES ${_nd_agent_crate_files})
    unset(_nd_agent_crate_files)

    list(APPEND API_PLUGIN_FILES
        src/web/api/promql/body.h
        src/web/api/promql/body.c
        src/web/api/promql/aclk-source.h
        src/web/api/promql/aclk-source.c
        src/web/api/promql/body-test.c
        src/web/api/promql/api.h
        src/web/api/promql/api.c
        src/web/api/promql/api-test.c
        src/web/api/promql/live-test.c
        src/web/api/promql/host-test.c
        src/web/api/promql/operations.h
        src/web/api/promql/operations.c
        src/web/api/promql/operations-test.c
        src/web/api/promql/metadata-test.c
        src/web/api/promql/samples-test.h
        src/web/api/promql/samples-test.c
    )
endif()

set(NETDATA_FILES
        ${COLLECTORS_ALL_FILES}
        ${DAEMON_FILES}
        ${API_PLUGIN_FILES}
        ${EXPORTING_ENGINE_FILES}
        ${HEALTH_PLUGIN_FILES}
        ${IDLEJITTER_PLUGIN_FILES}
        ${ML_FILES}
        ${PLUGINSD_PLUGIN_FILES}
        ${NRPC_FILES}
        ${RRD_PLUGIN_FILES}
        ${REGISTRY_PLUGIN_FILES}
        ${STATSD_PLUGIN_FILES}
        ${STREAMING_PLUGIN_FILES}
        ${WEB_PLUGIN_FILES}
        ${CLAIM_PLUGIN_FILES}
        ${ACLK_ALWAYS_BUILD}
        ${PROFILE_PLUGIN_FILES}
)

if(OS_LINUX)
        list(APPEND NETDATA_FILES
                ${DAEMON_LINUX_FILES}
                ${CGROUPS_PLUGIN_FILES}
                ${DISKSPACE_PLUGIN_FILES}
                ${PROC_PLUGIN_FILES}
                ${TC_PLUGIN_FILES}
                ${TIMEX_PLUGIN_FILES}
                ${INTERNAL_COLLECTORS_FILES}
        )

        if(ENABLE_SENTRY)
            list(APPEND NETDATA_FILES
                    ${DAEMON_SENTRY_FILES})
        endif()
elseif(OS_MACOS)
        list(APPEND NETDATA_FILES
                ${DAEMON_MACOS_FILES}
                ${MACOS_PLUGIN_FILES}
                ${TIMEX_PLUGIN_FILES}
                ${INTERNAL_COLLECTORS_FILES}
        )
elseif(OS_FREEBSD)
        list(APPEND NETDATA_FILES
                ${DAEMON_FREEBSD_FILES}
                ${FREEBSD_PLUGIN_FILES}
                ${TIMEX_PLUGIN_FILES}
                ${INTERNAL_COLLECTORS_FILES}
        )
elseif(OS_WINDOWS)
        list(APPEND NETDATA_FILES
                ${DAEMON_WINDOWS_FILES}
                ${WINDOWS_PLUGIN_FILES}
                ${INTERNAL_COLLECTORS_FILES}
        )
endif()

set_source_files_properties(src/aclk/schema-wrappers/proto_2_json.cc PROPERTIES COMPILE_OPTIONS "-Wno-unused-result")

#
# mqtt library
#
add_library(mqttwebsockets STATIC ${MQTT_WEBSOCKETS_FILES})

target_compile_options(mqttwebsockets PUBLIC -DMQTT_WSS_CUSTOM_ALLOC
                                             -DRBUF_CUSTOM_MALLOC
                                             -DMQTT_WSS_CPUSTATS)

target_include_directories(mqttwebsockets PUBLIC ${CMAKE_SOURCE_DIR}/aclk/helpers)

target_link_libraries(mqttwebsockets PRIVATE libnetdata)

#
# proto definitions
#
# aclk-schemas moved to Buf v2 (PR netdata/aclk-schemas#57): the module root is
# now "proto/" and internal imports are relative to it (e.g. "aclk/v1/lib.proto"),
# so protoc's include root must be the proto/ directory. Generated headers are
# therefore included without the "proto/" prefix (e.g. "aclk/v1/lib.pb.h").
netdata_protoc_generate_cpp("${CMAKE_SOURCE_DIR}/src/aclk/aclk-schemas/proto"
                            "${CMAKE_BINARY_DIR}/src/aclk/aclk-schemas"
                            ACLK_PROTO_BUILT_SRCS
                            ACLK_PROTO_BUILT_HDRS
                            ${ACLK_PROTO_DEFS})

list(APPEND ACLK_FILES ${ACLK_PROTO_BUILT_SRCS}
                       ${ACLK_PROTO_BUILT_HDRS})

#
# exporters
#

if(ENABLE_EXPORTER_MONGODB)
        if(MONGOC_FOUND)
                SET(HAVE_MONGOC True)
        else()
                SET(ENABLE_EXPORTER_MONGODB False)
        endif()
endif()

if(ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE)
        if (NOT SNAPPY_FOUND)
                include(CheckLibraryExists)
                check_library_exists(snappy snappy_compress "" HAVE_SNAPPY_LIB)

                if(HAVE_SNAPPY_LIB)
                        set(SNAPPY_INCLUDE_DIRS "")
                        set(SNAPPY_CFLAGS_OTHER "")
                        set(SNAPPY_LIBRARIES "-lsnappy")
                else()
                        message(FATAL_ERROR "Could not find snappy libraries with pkg-config or internal cmake checks.")
                endif()
        endif()

        netdata_protoc_generate_cpp("${CMAKE_SOURCE_DIR}/src/exporting/prometheus/remote_write"
                                    "${CMAKE_BINARY_DIR}/src/exporting/prometheus/remote_write"
                                    PROMETHEUS_REMOTE_WRITE_BUILT_SRCS
                                    PROMETHEUS_REMOTE_WRITE_BUILT_HDRS
                                    "src/exporting/prometheus/remote_write/remote_write.proto")

        list(APPEND PROMETHEUS_REMOTE_WRITE_EXPORTING_FILES
                    ${PROMETHEUS_REMOTE_WRITE_BUILT_SRCS}
                    ${PROMETHEUS_REMOTE_WRITE_BUILT_HDRS})

        set(ENABLE_PROMETHEUS_REMOTE_WRITE True)
endif()

#
# build netdata
#

# The manifest is referenced by netdata.rc at compile time; the configured copy
# lands in the source tree because that is where the .rc resolves it.
if(OS_WINDOWS)
        configure_file(packaging/windows/resources/netdata.manifest.in ${CMAKE_SOURCE_DIR}/packaging/windows/resources/netdata.manifest @ONLY)
endif()

if(CMAKE_C_COMPILER_ID MATCHES "^(GNU|Clang|AppleClang)$" AND
   NOT CMAKE_C_COMPILER_FRONTEND_VARIANT STREQUAL "MSVC")
        set_property(
                SOURCE src/daemon/unit_test_bridge.c
                APPEND PROPERTY COMPILE_OPTIONS "-fno-lto" "-fvisibility=hidden")
elseif(CMAKE_INTERPROCEDURAL_OPTIMIZATION)
        message(WARNING
                "Netdata test bridge cannot disable IPO for unsupported C compiler '${CMAKE_C_COMPILER_ID}'")
endif()

add_executable(netdata
        ${NETDATA_FILES}
        "${ACLK_FILES}"
        "$<$<BOOL:${ENABLE_EXPORTER_MONGODB}>:${MONGODB_EXPORTING_FILES}>"
        "$<$<BOOL:${ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE}>:${PROMETHEUS_REMOTE_WRITE_EXPORTING_FILES}>"
        "$<$<BOOL:${OS_WINDOWS}>:${NETDATA_RES_FILES}>"
)

target_compile_options(netdata PRIVATE
        "$<$<BOOL:${ENABLE_EXPORTER_MONGODB}>:${MONGOC_CFLAGS_OTHER}>"
        "$<$<BOOL:${ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE}>:${SNAPPY_CFLAGS_OTHER}>"
)

target_include_directories(netdata PRIVATE
        "${CMAKE_BINARY_DIR}/src/aclk/aclk-schemas"
        "$<$<BOOL:${ENABLE_EXPORTER_MONGODB}>:${MONGOC_INCLUDE_DIRS}>"
        "$<$<BOOL:${ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE}>:${SNAPPY_INCLUDE_DIRS}>"
)

target_link_libraries(netdata PRIVATE
        m
        libnetdata
        "$<$<BOOL:${HAVE_LIBRT}>:rt>"
        mqttwebsockets
        "$<$<BOOL:${ENABLE_EXPORTER_MONGODB}>:${MONGOC_LIBRARIES}>"
        "$<$<BOOL:${ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE}>:${SNAPPY_LIBRARIES}>"
        "$<$<BOOL:${OS_MACOS}>:${IOKIT};${FOUNDATION}>"
        "$<$<BOOL:${ENABLE_SENTRY}>:sentry>"
        PkgConfig::CURL
        "$<$<BOOL:${OS_WINDOWS}>:odbc32;setupapi;winspool>"
)

netdata_add_protobuf(netdata)

if(ENABLE_PROMQL)
    # The crates write their headers while Cargo builds them. These copies tell the build that the C files need them, and
    # keep their time when the content is the same, so that only a changed interface compiles C files again. The target
    # always runs, as Cargo's does, so no list of Rust files is needed here.
    set(_nd_rust_include "${CMAKE_BINARY_DIR}/rust-headers")
    add_custom_target(rust-headers
            COMMAND "${CMAKE_COMMAND}" -E copy_if_different
                    "${NETDATA_RUST_HEADER_DIR}/netdata-agent.h" "${_nd_rust_include}/netdata-agent.h"
            COMMAND "${CMAKE_COMMAND}" -E copy_if_different
                    "${NETDATA_RUST_HEADER_DIR}/netdata-promql.h" "${_nd_rust_include}/netdata-promql.h"
            BYPRODUCTS "${_nd_rust_include}/netdata-agent.h" "${_nd_rust_include}/netdata-promql.h"
            VERBATIM)
    add_dependencies(rust-headers cargo-build_netdata_promql_engine)
    add_dependencies(netdata rust-headers)
    target_include_directories(netdata PRIVATE "${_nd_rust_include}")

    # The Rust test cases that run inside the Agent, and the macro for the C code that calls them. NETDATA_INTERNAL_CHECKS
    # cannot stand for this: other builds than Debug set it too.
    if(CMAKE_BUILD_TYPE STREQUAL "Debug" AND ENABLE_UNITTESTS)
        corrosion_set_features(netdata_promql_engine FEATURES agent-tests)
        target_compile_definitions(netdata PRIVATE NETDATA_RUST_AGENT_TESTS=1)
    endif()

    # Rust calls functions of libnetdata by name. GNU ld reads the libraries once and in order, so libnetdata must also
    # come after the archive; mold does not need it, and hides a mistake here.
    corrosion_link_libraries(netdata_promql_engine libnetdata)

    if(CMAKE_SYSTEM_NAME STREQUAL "Linux" AND CMAKE_INTERPROCEDURAL_OPTIMIZATION
       AND CMAKE_CXX_COMPILER_ID STREQUAL "Clang" AND CMAKE_CXX_COMPILER_VERSION VERSION_LESS 15)
        # LLVMgold before 15 tries to parse newer Rust bitcode even in native ELF objects.
        # Strip only the link copy so Cargo's archive and C/C++ LTO remain intact.
        set(_nd_promql_native "${CMAKE_CURRENT_BINARY_DIR}/libnetdata_promql_native.a")
        add_custom_command(OUTPUT "${_nd_promql_native}"
                COMMAND "${CMAKE_OBJCOPY}" -R .llvmbc "$<TARGET_FILE:netdata_promql_engine-static>" "${_nd_promql_native}"
                DEPENDS netdata_promql_engine-static
                VERBATIM)
        add_custom_target(promql-native-archive DEPENDS "${_nd_promql_native}")
        add_dependencies(netdata promql-native-archive)
        target_link_libraries(netdata PRIVATE "${_nd_promql_native}"
                "$<TARGET_PROPERTY:netdata_promql_engine-static,INTERFACE_LINK_LIBRARIES>")
        target_link_options(netdata PRIVATE "$<TARGET_PROPERTY:netdata_promql_engine-static,INTERFACE_LINK_OPTIONS>")
    else()
        target_link_libraries(netdata PRIVATE netdata_promql_engine)
    endif()
    if(CMAKE_SYSTEM_NAME STREQUAL "MSYS")
        # MSYS startup lacks the PE TLS directory used by native UCRT Rust.
        # Take only its loader records, leaving startup and atexit to MSYS.
        get_filename_component(_nd_rust_bin "${RUSTC_EXECUTABLE}" DIRECTORY)
        set(_nd_crt "${_nd_rust_bin}/../lib/libmingw32.a")
        if(EXISTS "${_nd_crt}")
            set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${_nd_crt}")
            execute_process(COMMAND "${CMAKE_AR}" t "${_nd_crt}" OUTPUT_VARIABLE _nd_members)
            string(REGEX MATCH "[A-Za-z0-9_-]*tlssup[.]o" _nd_tls "${_nd_members}")
            if(NOT _nd_tls)
                message(FATAL_ERROR "Missing PE TLS support in ${_nd_crt}")
            endif()
            add_custom_command(OUTPUT "${CMAKE_CURRENT_BINARY_DIR}/${_nd_tls}"
                    COMMAND "${CMAKE_AR}" x "${_nd_crt}" "${_nd_tls}"
                    DEPENDS "${_nd_crt}" VERBATIM)
            target_sources(netdata PRIVATE "${CMAKE_CURRENT_BINARY_DIR}/${_nd_tls}")
        endif()
    endif()
endif()
