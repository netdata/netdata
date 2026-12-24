# SPDX-License-Identifier: GPL-3.0-or-later
# The build flag installs the runtime and a stock example. Only a separate
# operator-owned policy in CONFIG_DIR can authorize instrumentation.
include_guard()

if(ENABLE_PLUGIN_JAVA)
    add_go_target(java-plugin java.plugin src/go cmd/javaplugin)
    add_go_target(java-monitor-go nd-java-monitor src/go cmd/javamonitor)

    set(JAVA_BUNDLE_DIR "${CMAKE_BINARY_DIR}/java-bundle")
    file(GLOB_RECURSE JAVA_EXTENSION_SOURCES CONFIGURE_DEPENDS
         "${CMAKE_SOURCE_DIR}/src/collectors/java.plugin/extension/src/*")
    # Removing a source or service descriptor must invalidate the old JAR too.
    file(GENERATE OUTPUT "${JAVA_BUNDLE_DIR}/sources" CONTENT "${JAVA_EXTENSION_SOURCES}")
    add_custom_command(
        OUTPUT "${JAVA_BUNDLE_DIR}/complete"
               "${JAVA_BUNDLE_DIR}/install/attach/NetdataAttach.class"
               "${JAVA_BUNDLE_DIR}/install/runtime/bin/java"
               "${JAVA_BUNDLE_DIR}/install/netdata-javaagent-extension.jar"
               "${JAVA_BUNDLE_DIR}/install/opentelemetry-javaagent.jar"
               "${JAVA_BUNDLE_DIR}/install/opentelemetry-javaagent.LICENSE"
               "${JAVA_BUNDLE_DIR}/install/VERSIONS"
        COMMAND "${CMAKE_COMMAND}" "-DSOURCE_DIR=${CMAKE_SOURCE_DIR}"
                -P "${CMAKE_SOURCE_DIR}/packaging/java/build-bundle.cmake"
        DEPENDS packaging/java/build-bundle.cmake
                src/collectors/java.plugin/NetdataAttach.java
                src/collectors/java.plugin/extension/pom.xml
                "${JAVA_BUNDLE_DIR}/sources" ${JAVA_EXTENSION_SOURCES}
        COMMENT "Building the private Java monitoring bundle"
        VERBATIM)
    add_custom_target(java-bundle ALL DEPENDS "${JAVA_BUNDLE_DIR}/complete")
    add_dependencies(java-plugin java-monitor-go java-bundle)

    install(PROGRAMS "${CMAKE_BINARY_DIR}/java.plugin" "${CMAKE_BINARY_DIR}/nd-java-monitor"
            COMPONENT plugin-java DESTINATION ${PLUGINS_DEST})
    install(FILES src/go/plugin/java/config/java-activation.conf
            COMPONENT plugin-java DESTINATION ${LIBCONFIG_DEST})
    install(FILES src/collectors/java.plugin/opentelemetry-javaagent.properties
            COMPONENT plugin-java DESTINATION ${STOCK_DATA_DEST}/java)
    # Normalize permissions even under a permissive build umask. The target
    # user needs to run java and read the complete bundle, including legal/.
    install(DIRECTORY "${JAVA_BUNDLE_DIR}/install/"
            COMPONENT plugin-java DESTINATION ${STOCK_DATA_DEST}/java
            FILE_PERMISSIONS OWNER_READ OWNER_WRITE GROUP_READ WORLD_READ
            DIRECTORY_PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE WORLD_READ WORLD_EXECUTE
            REGEX "/runtime/(bin/[^/]+|lib/jspawnhelper|lib/jexec)$"
            PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE WORLD_READ WORLD_EXECUTE)
endif()
