# SPDX-License-Identifier: GPL-3.0-or-later
# ebpf-profiler.plugin: whole-host profiling with the OpenTelemetry eBPF
# profiler, exported as OTLP profiles to otel.plugin. Optional and off by
# default: the embedded profiler adds about 30 MB to the installation.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PLUGIN_EBPF_PROFILER)
    set(EBPF_PROFILER_PLUGIN_BIN ebpf-profiler.plugin)

    add_go_target(ebpf-profiler-plugin ${EBPF_PROFILER_PLUGIN_BIN}
                  src/collectors/ebpf.plugin/ebpfprofiler.plugin .)

    # setuid root: the plugin loads eBPF programs and reads the memory of the
    # processes it profiles.
    install(PROGRAMS ${CMAKE_BINARY_DIR}/${EBPF_PROFILER_PLUGIN_BIN}
            PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE SETUID
            COMPONENT plugin-ebpf-profiler
            DESTINATION ${PLUGINS_DEST})

    install(FILES src/collectors/ebpf.plugin/ebpfprofiler.plugin/ebpf-profiler.conf
            COMPONENT plugin-ebpf-profiler
            DESTINATION ${LIBCONFIG_DEST})
endif()
