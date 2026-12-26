--- packaging/cmake/Modules/NetdataSystemFiles.cmake.orig
+++ packaging/cmake/Modules/NetdataSystemFiles.cmake
@@ -46,7 +46,7 @@
 string(JOIN " " CONFIGURE_COMMAND "cmake" ${CONFIGURE_OPTIONS})

 set(BUILD_INFO_CMAKE_CACHE_ARCHIVE_NAME "build-info-cmake-cache.gz")
-set(BUILD_INFO_CMAKE_CACHE_ARCHIVE_PATH "usr/share/netdata")
+set(BUILD_INFO_CMAKE_CACHE_ARCHIVE_PATH "share/netdata")

 configure_file(packaging/cmake/config.cmake.h.in config.h)

@@ -73,7 +73,7 @@

 set(libsysdir_POST "${NETDATA_RUNTIME_PREFIX}/${SYSTEM_DEST}")
 set(pkglibexecdir_POST "${NETDATA_RUNTIME_PREFIX}/${LIBEXEC_DEST}")
-set(localstatedir_POST "${NETDATA_RUNTIME_PREFIX}/var")
+set(localstatedir_POST "/var")
 set(sbindir_POST "${NETDATA_BIN_DIR}")
 set(configdir_POST "${CONFIG_DIR}")
 set(libconfigdir_POST "${LIBCONFIG_DIR}")
@@ -714,8 +714,8 @@
             COMMAND "${CMAKE_COMMAND}" -E env
                 GOROOT=${GO_ROOT}
                 CGO_ENABLED=0
-                GOPROXY=https://proxy.golang.org,direct
-                "${GO_EXECUTABLE}" run -buildvcs=false -ldflags "${GO_LDFLAGS}" ./cmd/snmptrapprofilegen compress-zstd --rm
+                GOPROXY=off
+                "${GO_EXECUTABLE}" run -mod=vendor -buildvcs=false -ldflags "${GO_LDFLAGS}" ./cmd/snmptrapprofilegen compress-zstd --rm
                 "${SNMP_TRAP_PROFILE_PACK_DEFAULT_DIR}"
                 "${SNMP_TRAP_PROFILE_PACK_DIR}/catalogue.json"
             COMMAND "${CMAKE_COMMAND}" -E touch "${SNMP_TRAP_PROFILE_PACK_STAMP}"
