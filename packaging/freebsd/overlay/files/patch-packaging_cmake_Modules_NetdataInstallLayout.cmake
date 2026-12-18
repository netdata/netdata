--- packaging/cmake/Modules/NetdataInstallLayout.cmake.orig
+++ packaging/cmake/Modules/NetdataInstallLayout.cmake
@@ -40,25 +40,25 @@
 # re-exports them to its child plugins as NETDATA_*_DIR. BINDIR/NETDATA_BIN_DIR
 # are the same pairing for the daemon binary, with BINDIR set before
 # include(NetdataPlatform) because Windows overrides it.
-set(LIBEXEC_DEST "usr/libexec/netdata")
+set(LIBEXEC_DEST "libexec/netdata")
 set(PLUGINS_DEST "${LIBEXEC_DEST}/plugins.d")
-set(LIBDIR_DEST "usr/lib/netdata")
+set(LIBDIR_DEST "lib/netdata")
 set(LIBCONFIG_DEST "${LIBDIR_DEST}/conf.d")
 set(SYSTEM_DEST "${LIBDIR_DEST}/system")
 set(CONFIG_DEST "etc/netdata")
 set(CACHE_DEST "var/cache/netdata")
 set(LOG_DEST "var/log/netdata")
-set(VARLIB_DEST "var/lib/netdata")
+set(VARLIB_DEST "var/db/netdata")
 set(RUN_DEST "var/run/netdata")
-set(STOCK_DATA_DEST "usr/share/netdata")
+set(STOCK_DATA_DEST "share/netdata")

-set(CACHE_DIR "${NETDATA_RUNTIME_PREFIX}/${CACHE_DEST}")
+set(CACHE_DIR "/${CACHE_DEST}")
 set(CONFIG_DIR "${NETDATA_RUNTIME_PREFIX}/${CONFIG_DEST}")
 set(LIBCONFIG_DIR "${NETDATA_RUNTIME_PREFIX}/${LIBCONFIG_DEST}")
-set(LOG_DIR "${NETDATA_RUNTIME_PREFIX}/${LOG_DEST}")
+set(LOG_DIR "/${LOG_DEST}")
 set(PLUGINS_DIR "${NETDATA_RUNTIME_PREFIX}/${PLUGINS_DEST}")
 set(STOCK_DATA_DIR "${NETDATA_RUNTIME_PREFIX}/${STOCK_DATA_DEST}")
-set(VARLIB_DIR "${NETDATA_RUNTIME_PREFIX}/${VARLIB_DEST}")
+set(VARLIB_DIR "/${VARLIB_DEST}")
 set(NETDATA_BIN_DIR "${NETDATA_RUNTIME_PREFIX}/${BINDIR}")
 # WEB_DIR arrives install-relative and is declared in the options module. A
 # leading slash is tolerated because the Debian packaging passes an absolute path.
