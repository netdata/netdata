# SPDX-License-Identifier: GPL-3.0-or-later
# Installs the bundle while JVMs use the previous one. JAVA_BUNDLE and JAVA_BUNDLE_DEST are set by the caller.
#
# Every file is replaced by a rename. A JVM can end when a JAR changes that it has open, and it does not
# start when it finds the launcher missing or incomplete, which install(FILES) causes for a moment.
get_filename_component(target "${CMAKE_INSTALL_PREFIX}/${JAVA_BUNDLE_DEST}" ABSOLUTE)
set(target "$ENV{DESTDIR}${target}")
set(staged "${target}/.new")
message(STATUS "Installing: ${target}")

# Normalize permissions even under a permissive build umask. The target user needs to run java and read
# the complete bundle, including legal/.
set(directory_permissions DIRECTORY_PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE
    WORLD_READ WORLD_EXECUTE)
file(REMOVE_RECURSE "${staged}")
file(COPY "${JAVA_BUNDLE}/" DESTINATION "${staged}"
     FILE_PERMISSIONS OWNER_READ OWNER_WRITE GROUP_READ WORLD_READ
     ${directory_permissions}
     REGEX "/(remove\\.sh|runtime/(bin/[^/]+|lib/jspawnhelper|lib/jexec))$"
     PERMISSIONS OWNER_READ OWNER_WRITE OWNER_EXECUTE GROUP_READ GROUP_EXECUTE WORLD_READ WORLD_EXECUTE)
file(GLOB_RECURSE files RELATIVE "${staged}" "${staged}/*")
# Only the directories. No file has this name.
file(COPY "${staged}/" DESTINATION "${target}" ${directory_permissions}
     FILES_MATCHING PATTERN "/")

# Otherwise a crash of the host could leave renamed files without their contents.
execute_process(COMMAND sync -f "${staged}" RESULT_VARIABLE result OUTPUT_QUIET ERROR_QUIET)
if(NOT result STREQUAL "0")
    execute_process(COMMAND sync)
endif()

# The launcher ignores files of another version. Services read start.env, so it comes last.
list(REMOVE_ITEM files netdata-java-start.jar start.env)
foreach(name IN LISTS files ITEMS netdata-java-start.jar start.env)
    file(RENAME "${staged}/${name}" "${target}/${name}")
    list(APPEND CMAKE_INSTALL_MANIFEST_FILES "${target}/${name}")
endforeach()
file(REMOVE_RECURSE "${staged}")
