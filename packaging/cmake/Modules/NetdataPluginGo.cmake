# SPDX-License-Identifier: GPL-3.0-or-later
# Go binaries and configuration gated on ENABLE_PLUGIN_GO.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PLUGIN_GO)
    if (OS_WINDOWS)
        set(GO_PLUGIN_BIN go.d.plugin.exe)
    else()
        set(GO_PLUGIN_BIN go.d.plugin)
    endif()

    add_go_target(go-plugin ${GO_PLUGIN_BIN} src/go cmd/godplugin)

    install(PROGRAMS ${CMAKE_BINARY_DIR}/${GO_PLUGIN_BIN}
            COMPONENT plugin-go
            DESTINATION ${PLUGINS_DEST})

    if (OS_WINDOWS)
        set(SNMP_TRAP_PROFILE_GEN_BIN snmp-trap-profile-gen.exe)
    else()
        set(SNMP_TRAP_PROFILE_GEN_BIN snmp-trap-profile-gen)
    endif()

    add_go_target(snmp_trap_profile_gen ${SNMP_TRAP_PROFILE_GEN_BIN} src/go cmd/snmptrapprofilegen)

    install(PROGRAMS ${CMAKE_BINARY_DIR}/${SNMP_TRAP_PROFILE_GEN_BIN}
            COMPONENT plugin-go
            DESTINATION ${PLUGINS_DEST})

    if(OS_LINUX)
        add_go_target(otelcol-plugin otelcol.plugin src/go cmd/otelcolplugin)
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
        install(FILES src/go/plugin/otelcol/config/otelcol/pipeline.conf
                COMPONENT plugin-otelcol
                DESTINATION ${LIBCONFIG_DEST}/otelcol)
        netdata_add_deb_copyright(plugin-otelcol netdata-plugin-otelcol)
    endif()

    # Build and install nd-mcp (stdio-golang bridge) exactly like go.d.plugin
    if(ENABLE_ND_MCP)
        if (OS_WINDOWS)
            set(ND_MCP_NAME nd-mcp.exe)
        else()
            set(ND_MCP_NAME nd-mcp)
        endif()

        add_go_target(nd-mcp-target ${ND_MCP_NAME} src/web/mcp/bridges/stdio-golang .)
        install(PROGRAMS
                ${CMAKE_BINARY_DIR}/${ND_MCP_NAME}
                COMPONENT ${NETDATA_ND_MCP_COMPONENT}
                DESTINATION "${BINDIR}")
    endif()
endif()
