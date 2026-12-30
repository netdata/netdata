# SPDX-License-Identifier: GPL-3.0-or-later
# java.plugin: the experimental Java monitoring plugin, its privileged helper,
# its config tree and its private Java bundle.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.
#
# The option's guard in NetdataOptions.cmake limits the plugin to native x86-64
# Linux source builds. The jobs of the stock rule load no agent.

include_guard()

if(ENABLE_PLUGIN_JAVA)
    add_go_target(java-plugin java.plugin src/go cmd/javaplugin)
    add_go_target(java-monitor-go nd-java-monitor src/go cmd/javamonitor)

    set(JAVA_BUNDLE_DIR "${CMAKE_BINARY_DIR}/java-bundle")
    file(GLOB_RECURSE JAVA_EXTENSION_SOURCES CONFIGURE_DEPENDS
         "${CMAKE_SOURCE_DIR}/src/collectors/java.plugin/extension/src/*")
    configure_file(src/collectors/java.plugin/opentelemetry-javaagent.properties.in
                   opentelemetry-javaagent.properties @ONLY)
    configure_file(src/collectors/java.plugin/start.env.in start.env @ONLY)
    # Removing a source or service descriptor must invalidate the old JAR too.
    file(GENERATE OUTPUT "${JAVA_BUNDLE_DIR}/sources" CONTENT "${JAVA_EXTENSION_SOURCES}")
    add_custom_command(
        OUTPUT "${JAVA_BUNDLE_DIR}/complete"
               "${JAVA_BUNDLE_DIR}/install/attach/NetdataAttach.class"
               "${JAVA_BUNDLE_DIR}/install/attach/org/netdata/start/Eligibility.class"
               "${JAVA_BUNDLE_DIR}/install/attach/org/netdata/start/Memory.class"
               "${JAVA_BUNDLE_DIR}/install/runtime/bin/java"
               "${JAVA_BUNDLE_DIR}/install/netdata-java-start.jar"
               "${JAVA_BUNDLE_DIR}/install/netdata-javaagent-extension.jar"
               "${JAVA_BUNDLE_DIR}/install/opentelemetry-javaagent.jar"
               "${JAVA_BUNDLE_DIR}/install/opentelemetry-javaagent.LICENSE"
               "${JAVA_BUNDLE_DIR}/install/opentelemetry-javaagent.properties"
               "${JAVA_BUNDLE_DIR}/install/remove.sh"
               "${JAVA_BUNDLE_DIR}/install/start.env"
               "${JAVA_BUNDLE_DIR}/install/VERSIONS"
        COMMAND "${CMAKE_COMMAND}" "-DSOURCE_DIR=${CMAKE_SOURCE_DIR}"
                -P "${CMAKE_SOURCE_DIR}/packaging/java/build-bundle.cmake"
        DEPENDS packaging/java/build-bundle.cmake
                packaging/java/BundleList.java
                packaging/java/remove-bundle.sh
                src/collectors/java.plugin/NetdataAttach.java
                src/collectors/java.plugin/launcher/MANIFEST.MF
                src/collectors/java.plugin/launcher/org/netdata/start/Eligibility.java
                src/collectors/java.plugin/launcher/org/netdata/start/Launcher.java
                src/collectors/java.plugin/launcher/org/netdata/start/Memory.java
                "${CMAKE_BINARY_DIR}/opentelemetry-javaagent.properties"
                "${CMAKE_BINARY_DIR}/start.env"
                src/collectors/java.plugin/extension/pom.xml
                "${JAVA_BUNDLE_DIR}/sources" ${JAVA_EXTENSION_SOURCES}
        COMMENT "Building the private Java monitoring bundle"
        VERBATIM)
    add_custom_target(java-bundle ALL DEPENDS "${JAVA_BUNDLE_DIR}/complete")
    add_dependencies(java-plugin java-monitor-go java-bundle)

    install(PROGRAMS "${CMAKE_BINARY_DIR}/java.plugin" "${CMAKE_BINARY_DIR}/nd-java-monitor"
            COMPONENT plugin-java
            DESTINATION ${PLUGINS_DEST})

    install(FILES src/go/plugin/java/config/java.conf
            COMPONENT plugin-java
            DESTINATION ${LIBCONFIG_DEST})

    install(DIRECTORY src/go/plugin/java/config/java
            COMPONENT plugin-java
            DESTINATION ${LIBCONFIG_DEST}
            FILES_MATCHING PATTERN "*.conf")

    install(CODE "set(JAVA_BUNDLE \"${JAVA_BUNDLE_DIR}/install\")\nset(JAVA_BUNDLE_DEST \"${STOCK_DATA_DEST}/java\")"
            COMPONENT plugin-java)
    install(SCRIPT packaging/java/install-bundle.cmake COMPONENT plugin-java)
endif()
