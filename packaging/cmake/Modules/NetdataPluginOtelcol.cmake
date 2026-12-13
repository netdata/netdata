# SPDX-License-Identifier: GPL-3.0-or-later
# otelcol.plugin: the managed OpenTelemetry Collector plugin, its bundled
# Collector worker (netdata-otelcol) and its config tree. Built with the Go
# plugins on Linux.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PLUGIN_GO AND OS_LINUX)
    add_go_target(otelcol-plugin otelcol.plugin src/go cmd/otelcolplugin)
    # add_go_target tracks only Go sources; rebuild when the embedded files change too.
    add_custom_command(OUTPUT otelcol.plugin APPEND DEPENDS
                       src/go/plugin/otelcol/collector/pipeline/charts.yaml
                       src/go/plugin/otelcol/collector/pipeline/config_schema.json)

    add_go_target(netdata-otelcol-worker netdata-otelcol src/go/otel-collector .)

    install(PROGRAMS
            ${CMAKE_BINARY_DIR}/otelcol.plugin
            ${CMAKE_BINARY_DIR}/netdata-otelcol
            COMPONENT plugin-otelcol
            DESTINATION ${PLUGINS_DEST})

    install(DIRECTORY COMPONENT plugin-otelcol DESTINATION ${CONFIG_DEST}/otelcol/pipelines)

    install(FILES src/go/plugin/otelcol/config/otelcol.conf
            COMPONENT plugin-otelcol
            DESTINATION ${LIBCONFIG_DEST})

    install(FILES src/go/plugin/otelcol/config/otelcol/pipeline.conf
            COMPONENT plugin-otelcol
            DESTINATION ${LIBCONFIG_DEST}/otelcol)

    netdata_add_deb_copyright(plugin-otelcol netdata-plugin-otelcol)
endif()
