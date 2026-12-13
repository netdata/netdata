# SPDX-License-Identifier: GPL-3.0-or-later
# ha.plugin: the experimental high availability coordinator plugin, its config tree and its stock alerts.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PLUGIN_HA)
    if (OS_WINDOWS)
        set(HA_GO_PLUGIN_BIN ha.plugin.exe)
    else()
        set(HA_GO_PLUGIN_BIN ha.plugin)
    endif()

    add_go_target(ha-go-plugin ${HA_GO_PLUGIN_BIN} src/go cmd/haplugin)

    install(PROGRAMS ${CMAKE_BINARY_DIR}/${HA_GO_PLUGIN_BIN}
            COMPONENT plugin-ha
            DESTINATION ${PLUGINS_DEST})

    install(FILES src/go/plugin/ha/config/ha.conf
            COMPONENT plugin-ha
            DESTINATION ${LIBCONFIG_DEST})

    install(DIRECTORY src/go/plugin/ha/config/ha
            COMPONENT plugin-ha
            DESTINATION ${LIBCONFIG_DEST}
            FILES_MATCHING PATTERN "*.conf")

    install(DIRECTORY src/go/plugin/ha/config/health.d
            COMPONENT plugin-ha
            DESTINATION ${LIBCONFIG_DEST}
            FILES_MATCHING PATTERN "*.conf")
endif()
