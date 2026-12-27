# SPDX-License-Identifier: GPL-3.0-or-later
# Invoked in the build tree. Keep the toolchain and downloads private to it.
cmake_minimum_required(VERSION 3.16...3.30)
set(bundle "${CMAKE_CURRENT_BINARY_DIR}/java-bundle")
set(source "${SOURCE_DIR}/src/collectors/java.plugin")
if(NOT EXISTS "${source}/NetdataAttach.java" OR NOT EXISTS "${CMAKE_CURRENT_BINARY_DIR}/CMakeCache.txt")
    message(FATAL_ERROR "Run the java-bundle target in a configured Netdata build tree")
endif()
set(jdk "${bundle}/tools/jdk-21.0.12.1+1")
set(maven "${bundle}/tools/apache-maven-3.9.11")
set(central "https://repo.maven.apache.org/maven2")

function(download_fixed url name algorithm digest)
    set(destination "${bundle}/downloads/${name}")
    file(DOWNLOAD "${url}" "${destination}" EXPECTED_HASH "${algorithm}=${digest}"
         TLS_VERIFY ON INACTIVITY_TIMEOUT 90 STATUS result)
    list(GET result 0 status)
    if(NOT status EQUAL 0)
        message(FATAL_ERROR "Java bundle download failed for ${name}: ${result}")
    endif()
endfunction()

function(run_tool)
    execute_process(COMMAND ${ARGV} WORKING_DIRECTORY "${bundle}/tools" RESULT_VARIABLE result)
    if(NOT result STREQUAL "0")
        message(FATAL_ERROR "Java bundle: ${ARGV0} failed in ${bundle}/tools (status ${result})")
    endif()
endfunction()

file(MAKE_DIRECTORY "${bundle}/downloads")
set(jdk_name "OpenJDK21U-jdk_x64_linux_hotspot_21.0.12.1_1.tar.gz")
download_fixed("https://github.com/adoptium/temurin21-binaries/releases/download/jdk-21.0.12.1%2B1/${jdk_name}"
               "${jdk_name}" SHA256 ce79869e1307ed8ee1e2baa86a412b1eb5b75d10a01006d788a6f968bcfaee94)
download_fixed("${central}/org/apache/maven/apache-maven/3.9.11/apache-maven-3.9.11-bin.tar.gz"
               maven.tar.gz SHA512 bcfe4fe305c962ace56ac7b5fc7a08b87d5abd8b7e89027ab251069faebee516b0ded8961445d6d91ec1985dfe30f8153268843c89aa392733d1a3ec956c9978)
download_fixed("${central}/io/opentelemetry/javaagent/opentelemetry-javaagent/2.34.0/opentelemetry-javaagent-2.34.0.jar"
               opentelemetry-javaagent.jar SHA256 da44154cea128257779c8a782b9651fd7c0c6aa177cd3810f9a867ac8509555d)
download_fixed("https://raw.githubusercontent.com/open-telemetry/opentelemetry-java-instrumentation/c220c0c83d8bdf04be7d41276624dfb83b1c91fd/LICENSE"
               opentelemetry-javaagent.LICENSE SHA256 c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4)

# Compile into an empty tree. Maven's incremental compiler can leave deleted
# classes in the extension and jlink requires a nonexistent destination.
file(REMOVE_RECURSE "${bundle}/tools" "${bundle}/install" "${bundle}/extension-build")
file(MAKE_DIRECTORY "${bundle}/tools" "${bundle}/install/attach")
run_tool("${CMAKE_COMMAND}" -E tar xf "${bundle}/downloads/${jdk_name}")
run_tool("${CMAKE_COMMAND}" -E tar xf "${bundle}/downloads/maven.tar.gz")
run_tool("${jdk}/bin/javac" --release 17 --add-modules jdk.attach
         -d "${bundle}/install/attach" "${source}/NetdataAttach.java")
run_tool("${jdk}/bin/jlink" --add-modules jdk.attach --strip-debug --no-header-files
         --no-man-pages --output "${bundle}/install/runtime")
run_tool("${CMAKE_COMMAND}" -E env "JAVA_HOME=${jdk}" "MAVEN_SKIP_RC=1" "MAVEN_OPTS="
         "${maven}/bin/mvn" --batch-mode --strict-checksums --no-transfer-progress
         "-Dmaven.repo.local=${bundle}/maven-repository"
         "-Dnetdata.build.directory=${bundle}/extension-build"
         "-Dproject.build.outputTimestamp=2000-01-01T00:00:00Z"
         -f "${source}/extension/pom.xml" package)

configure_file("${bundle}/downloads/opentelemetry-javaagent.jar" "${bundle}/install/opentelemetry-javaagent.jar" COPYONLY)
configure_file("${bundle}/downloads/opentelemetry-javaagent.LICENSE" "${bundle}/install/opentelemetry-javaagent.LICENSE" COPYONLY)
configure_file("${bundle}/extension-build/netdata-javaagent-extension-1.0.jar"
               "${bundle}/install/netdata-javaagent-extension.jar" COPYONLY)
file(WRITE "${bundle}/install/VERSIONS"
     "Temurin JDK 21.0.12.1+1\nOpenTelemetry Java agent 2.34.0\nNetdata Java agent extension 1.0\nNetdata Java protocol 1\n")
file(WRITE "${bundle}/complete" "complete\n")
