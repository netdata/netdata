# SPDX-License-Identifier: GPL-3.0-or-later
# Build options, the package-format validation they feed, and the per-format component remap.
#
# Every build option is declared here and nowhere else. include()d rather than
# add_subdirectory()d so CMAKE_CURRENT_SOURCE_DIR and CMAKE_CURRENT_BINARY_DIR
# keep pointing at the repository and build roots, which every relative path
# below depends on. Nothing here may use CMAKE_CURRENT_LIST_DIR.
#
# Ordering contract, and it is the reason this file is included where it is:
# everything here runs before every consumer, because an option read before its
# declaration takes the unset value rather than the default. Do not move the
# include() later without checking that.
#
# Kept as one unit: splitting the option() calls from the validation and the remap that consume them would manufacture modularity without providing any.

include_guard()

include(CMakeDependentOption)

# The dependent options below gate on OS_*/CPU_*. Without them they would not
# error - cmake_dependent_option reads an undefined OS_* as false and silently
# forces every one of them off.
include(NetdataPlatform)

# Toolchain and link knobs. Their readers sit in the root file a few lines below
# this module's include, and in NetdataCompilerFlags.cmake, so they are declared first.
option(STATIC_BUILD "Use static linking instead of dynamic linking for the build." FALSE)
mark_as_advanced(STATIC_BUILD)

option(USE_CXX_11 "Use C++11 instead of C++17 (should only be used on legacy systems that cannot support C++17, may disable some features)" False)
mark_as_advanced(USE_CXX_11)

option(USE_MOLD "If the MOLD linker is available on the system, use it instead of the default linker." TRUE)

# Hardening is off and LTO is on for shipping builds; a Debug build inverts both.
# CMAKE_BUILD_TYPE is settled before project(), so the fork is decided by the time
# this runs. One declaration each: the two arms differed only in the default, and
# keeping two copies of the same help string in step by hand was the older shape.
if(CMAKE_BUILD_TYPE STREQUAL "Debug")
  set(_nd_hardening_default TRUE)
  set(_nd_lto_default FALSE)
else()
  set(_nd_hardening_default FALSE)
  set(_nd_lto_default TRUE)
endif()
option(DISABLE_HARDENING "Disable adding extra compiler flags for hardening" ${_nd_hardening_default})
option(USE_LTO "Attempt to use LTO when building. Defaults to being enabled if supported for release builds." ${_nd_lto_default})
unset(_nd_hardening_default)
unset(_nd_lto_default)

# Build otel-plugin and netflow-plugin at the same time instead of one after the
# other (NetdataRust.cmake). It roughly doubles the peak memory of the Rust part
# of the build, so AUTO enables it only when the build has enough memory.
set(USE_PARALLEL_RUST_BUILDS AUTO CACHE STRING
    "Build the Rust plugins in parallel: AUTO (when the build host has at least 15 GiB of memory), ON or OFF")
set_property(CACHE USE_PARALLEL_RUST_BUILDS PROPERTY STRINGS AUTO ON OFF)
string(TOUPPER "${USE_PARALLEL_RUST_BUILDS}" _nd_parallel_rust_builds)
if(NOT _nd_parallel_rust_builds MATCHES "^(AUTO|ON|OFF|TRUE|FALSE|YES|NO|1|0)$")
  message(FATAL_ERROR "USE_PARALLEL_RUST_BUILDS must be AUTO, ON or OFF, not '${USE_PARALLEL_RUST_BUILDS}'")
endif()
unset(_nd_parallel_rust_builds)

option(ENABLE_ADDRESS_SANITIZER "Build with address sanitizer enabled" False)
mark_as_advanced(ENABLE_ADDRESS_SANITIZER)

# Declared under the platform that reads it, so no other platform gains the entry.
if(OS_WINDOWS)
  set(NETDATA_WINDOWS_PATH_PREFIX "C:\\Program Files\\Netdata" CACHE STRING
      "Native Windows install prefix used to derive runtime paths")
endif()

# This is intended to make life easier for developers who are working on one
# specific feature.
#
# NOTE: DO NOT USE THIS OPTION FOR PRODUCTION BUILDS.
option(DEFAULT_FEATURE_STATE "Specify the default state for most optional features" True)
mark_as_advanced(DEFAULT_FEATURE_STATE)

# Developer-only parallel notifier. No install rule until the production migration.
option(ENABLE_ALARM_NOTIFY_GO "Build the experimental Go notifier for local development" OFF)

# High-level features
option(ENABLE_ML "Enable machine learning features" ${DEFAULT_FEATURE_STATE})

option(ENABLE_DBENGINE "Enable dbengine metrics storage" True)
option(ENABLE_UNITTESTS "Build the unit tests and test tools behind netdata -W into the agent" True)
option(ENABLE_DASHBOARD "Enable local dashboard" True)
mark_as_advanced(ENABLE_DASHBOARD)

# Data collection plugins
option(ENABLE_PLUGIN_GO "Enable metric collectors written in Go" ${DEFAULT_FEATURE_STATE})
cmake_dependent_option(ENABLE_ND_MCP "Build nd-mcp stdio-to-websocket bridge for MCP integration" ${DEFAULT_FEATURE_STATE} "ENABLE_PLUGIN_GO" False)
option(ENABLE_PLUGIN_SCRIPTS "Enable the experimental scripts plugin (Nagios compatibility module)" ON)
option(ENABLE_PLUGIN_STATSD "Enable the experimental Go StatsD plugin (statsd.plugin)" OFF)
# On by default only on Linux and Windows, the poller platforms it ships for;
# other platforms can still opt in, so this is not a cmake_dependent_option.
if(OS_LINUX OR OS_WINDOWS)
  set(_nd_ha_default ${DEFAULT_FEATURE_STATE})
else()
  set(_nd_ha_default OFF)
endif()
option(ENABLE_PLUGIN_HA "Enable the experimental high availability coordinator plugin (ha.plugin)" ${_nd_ha_default})
unset(_nd_ha_default)
# On by default only on Linux and Windows, the poller platforms it ships for;
# other platforms can still opt in, so this is not a cmake_dependent_option.
if(OS_LINUX OR OS_WINDOWS)
  set(_nd_wmi_default ${DEFAULT_FEATURE_STATE})
else()
  set(_nd_wmi_default OFF)
endif()
option(ENABLE_PLUGIN_WMI "Enable the remote Windows WMI plugin (wmi.plugin)" ${_nd_wmi_default})
unset(_nd_wmi_default)
if(ENABLE_PLUGIN_IPMI AND NOT OS_LINUX)
  message(FATAL_ERROR "The Go IPMI plugin requires Linux")
endif()
cmake_dependent_option(ENABLE_PLUGIN_IPMI "Enable the Go IPMI plugin (ipmi.plugin)" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_DEM "Enable digital experience monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_OTEL "Enable collection of OpenTelemetry metrics and logs" ${DEFAULT_FEATURE_STATE} "OS_LINUX OR OS_MACOS" False)
cmake_dependent_option(ENABLE_PLUGIN_NETFLOW "Enable NetFlow/IPFIX/sFlow flow analysis plugin" False "NOT OS_WINDOWS" False)
cmake_dependent_option(ENABLE_PLUGIN_PYTHON "Enable metric collectors written in Python" ${DEFAULT_FEATURE_STATE} "NOT OS_WINDOWS" False)

option(ENABLE_PLUGIN_APPS "Enable per-process resource usage monitoring" ${DEFAULT_FEATURE_STATE})
cmake_dependent_option(ENABLE_PLUGIN_CHARTS "Enable metric collectors written in Bash" ${DEFAULT_FEATURE_STATE} "NOT OS_WINDOWS" False)
cmake_dependent_option(ENABLE_PLUGIN_CUPS "Enable CUPS monitoring" ${DEFAULT_FEATURE_STATE} "NOT OS_WINDOWS" False)

cmake_dependent_option(ENABLE_PLUGIN_FREEIPMI "Enable IPMI monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX OR OS_FREEBSD" False)

cmake_dependent_option(ENABLE_PLUGIN_CGROUP_NETWORK "Enable Linux CGroup network usage monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_CGROUPS_LOOKUP_SERVER "Enable cgroups.plugin CGROUPS_LOOKUP netipc server" True "OS_LINUX" False)
cmake_dependent_option(ENABLE_CGROUPS_LOOKUP_TEST_CLIENT "Build cgroups.plugin CGROUPS_LOOKUP test client" False "ENABLE_CGROUPS_LOOKUP_SERVER" False)
cmake_dependent_option(ENABLE_CGROUP_NAME "Build the cgroup-name helper" True "OS_LINUX;ENABLE_PLUGIN_GO" False)
cmake_dependent_option(ENABLE_PLUGIN_DEBUGFS "Enable Linux DebugFS metric collection" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
# eBPF support is 64-bit only: the legacy BPF objects we ship are fetched with no
# architecture dimension (see NetdataEBPFLegacy.cmake - only libc varies), 32-bit
# kernels provide no BTF to build CO-RE programs from, and the loaders share struct
# layouts with the BPF side. On a 32-bit userland the plugin builds and installs but
# cannot load a single program - it exits 1 and netdata disables it.
cmake_dependent_option(ENABLE_PLUGIN_EBPF "Enable Linux eBPF metric collection" ${DEFAULT_FEATURE_STATE} "OS_LINUX;CMAKE_SIZEOF_VOID_P EQUAL 8" False)

if(OS_LINUX AND NOT CMAKE_SIZEOF_VOID_P EQUAL 8)
    message(STATUS "eBPF plugin disabled: requires a 64-bit userland (pointer size is ${CMAKE_SIZEOF_VOID_P} bytes)")
endif()

cmake_dependent_option(ENABLE_LEGACY_EBPF_PROGRAMS "Enable eBPF programs for kernels without BTF support" True "ENABLE_PLUGIN_EBPF" False)
mark_as_advanced(ENABLE_LEGACY_EBPF_PROGRAMS)
cmake_dependent_option(ENABLE_PLUGIN_LOCAL_LISTENERS "Enable local listening socket tracking (including service auto-discovery support)" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
option(ENABLE_PLUGIN_NETWORK_VIEWER "Enable network viewer functionality" ${DEFAULT_FEATURE_STATE})
cmake_dependent_option(ENABLE_PLUGIN_NFACCT "Enable Linux NFACCT metric collection" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_PERF "Enable Linux performance counter monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_SLABINFO "Enable Linux kernel SLAB allocator monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_SYSTEMD_JOURNAL "Enable systemd journal log collection" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_SYSTEMD_UNITS "Enable systemd units information collection" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)
cmake_dependent_option(ENABLE_PLUGIN_XENSTAT "Enable Xen domain monitoring" ${DEFAULT_FEATURE_STATE} "OS_LINUX" False)

cmake_dependent_option(ENABLE_PLUGIN_IBM "Enable IBM ecosystem collectors (requires CGO)" False "OS_LINUX AND CPU_X86_64" False)

# Metrics exporters
option(ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE "Enable exporting to Prometheus via remote write API" ${DEFAULT_FEATURE_STATE})
option(ENABLE_EXPORTER_MONGODB "Enable exporting to MongoDB" ${DEFAULT_FEATURE_STATE})

# Vendoring
option(ENABLE_BUNDLED_JSONC "Force use of a vendored copy of JSON-C" False)
option(ENABLE_BUNDLED_YAML "Force use of a vendored copy of libyaml" False)
option(ENABLE_BUNDLED_PROTOBUF "Use a vendored copy of protobuf" False)
option(ENABLE_BUNDLED_SQLITE "Use a vendored copy of SQLite, turn off to use the system library" True)

# Optional system libraries. Each one is used when pkg-config finds it, which
# makes the result depend on what the build host has installed. A distribution
# that builds all its packages in one shared sysroot cannot control that, so
# these let it decline a library, or the one tool that needs it, explicitly.
option(USE_ZSTD "Use zstd for compression if it is found" True)
option(USE_BROTLI "Use brotli for compression if it is found" True)
option(USE_LIBMNL "Use libmnl if it is found" True)
option(USE_LIBCAP "Use libcap for capabilities if it is found" True)
option(ENABLE_LOG2JOURNAL "Build log2journal if PCRE2 is found" True)

# buildinfo shows the compiler and linker flags of the build, and the CMake
# cache is installed next to the agent for the same purpose. Both name the
# build tree and the sysroot (-I, -L, -ffile-prefix-map), so the installed
# files differ between two builds of the same source in different locations.
# Turn this off to keep them out of the installed files. That removes this
# source of differences, it does not make a build reproducible on its own.
option(RECORD_BUILD_ENVIRONMENT "Record the compiler flags and the CMake cache of the build in the installed agent" True)
mark_as_advanced(RECORD_BUILD_ENVIRONMENT)

# The user account the installed agent runs as; reaches the service templates,
# edit-config and config.h. The last -D-only knob of the settable-but-declared-
# nowhere class this module was created to eliminate.
set(NETDATA_USER "netdata" CACHE STRING "User account the Netdata Agent runs as")
mark_as_advanced(NETDATA_USER)

# Other optional functionality
option(ENABLE_SENTRY "Build with Sentry Native crash reporting" False)
mark_as_advanced(ENABLE_SENTRY)

# Consumed by src/daemon/sentry-native/ through config.h; the release pipeline
# passes all three from packaging/build-package.sh. Empty means unset: the
# #cmakedefine lines they feed stay undefined and crash reporting stays off.
set(NETDATA_SENTRY_ENVIRONMENT "" CACHE STRING "Sentry environment name reported with crash events")
set(NETDATA_SENTRY_DIST "" CACHE STRING "Sentry distribution channel reported with crash events")
set(NETDATA_SENTRY_DSN "" CACHE STRING "Sentry DSN crash events are submitted to")
mark_as_advanced(NETDATA_SENTRY_ENVIRONMENT NETDATA_SENTRY_DIST NETDATA_SENTRY_DSN)

# One enum selects the install-tree layout: bundle (self-contained - the static
# installer, kickstart-from-source, dev builds, plain cmake --install), or a
# native package kind. packaging/build-package.sh passes deb/rpm; the Windows
# build scripts pass msi.
set(NETDATA_PACKAGE_KIND "bundle" CACHE STRING
    "Install-tree layout: bundle (self-contained), deb, rpm, msi")
set_property(CACHE NETDATA_PACKAGE_KIND PROPERTY STRINGS bundle deb rpm msi)
mark_as_advanced(NETDATA_PACKAGE_KIND)
if(NOT NETDATA_PACKAGE_KIND MATCHES "^(bundle|deb|rpm|msi)$")
        message(FATAL_ERROR "Invalid NETDATA_PACKAGE_KIND '${NETDATA_PACKAGE_KIND}' (expected bundle, deb, rpm, or msi)")
endif()

# The two names the enum replaced die loudly, not silently: CMake answers an
# unused -D with a non-fatal end-of-configure notice that nothing fails on, and
# netdata-installer.sh forwards NETDATA_CMAKE_OPTIONS verbatim, so an old
# invocation would otherwise configure a bundle build while believing it asked
# for a package. Only truthy/non-empty values trip - a stale build directory
# whose cache carries the old defaults meant bundle anyway and passes. (A stale
# WINDOWS dev tree last configured in service/package mode trips loudly and
# needs one wipe - accepted; loud beats a silent bundle build.)
if(BUILD_FOR_PACKAGING OR NOT "${NETDATA_PACKAGING_FORMAT}" STREQUAL "")
        message(FATAL_ERROR "BUILD_FOR_PACKAGING and NETDATA_PACKAGING_FORMAT were replaced by NETDATA_PACKAGE_KIND (bundle, deb, rpm, msi). Update the invocation.")
endif()

# Derived, not settable: the one token for "this build stages a native package",
# so consumers do not each spell out the disjunction of kinds.
if(NETDATA_PACKAGE_KIND STREQUAL "bundle")
        set(NETDATA_NATIVE_PACKAGE FALSE)
else()
        set(NETDATA_NATIVE_PACKAGE TRUE)
endif()

option(ENABLE_PLUGIN_JAVA "Build experimental live Java monitoring (java.plugin)" OFF)
if(ENABLE_PLUGIN_JAVA)
  # The private JDK runs on the build host as well as on the target.
  if(NETDATA_NATIVE_PACKAGE OR STATIC_BUILD OR CMAKE_CROSSCOMPILING
            OR NOT OS_LINUX OR NOT CPU_X86_64 OR NOT CMAKE_SIZEOF_VOID_P EQUAL 8)
    message(FATAL_ERROR "java.plugin requires a non-static Linux x86-64 glibc source build")
  endif()
  include(CheckSymbolExists)
  check_symbol_exists(__GLIBC__ "features.h" NETDATA_JAVA_HAVE_GLIBC)
  if(NOT NETDATA_JAVA_HAVE_GLIBC)
    message(FATAL_ERROR "java.plugin requires glibc")
  endif()
endif()

cmake_dependent_option(ENABLE_PLUGIN_EBPF_DEV "Build the developer-only Go framework eBPF plugin" OFF
        "OS_LINUX;CMAKE_SIZEOF_VOID_P EQUAL 8;NOT NETDATA_NATIVE_PACKAGE;NOT STATIC_BUILD" OFF)

# CPack only emits Recommends: from CMake 4.1 on; older versions ignore the
# variables silently, which would strip the weak dependencies from the RPMs
# without any build failure. Checked here rather than in Packaging.cmake so
# the configure fails fast.
if(NETDATA_PACKAGE_KIND STREQUAL "rpm" AND CMAKE_VERSION VERSION_LESS 4.1)
        message(FATAL_ERROR "RPM packaging requires CMake >= 4.1 (CPack weak-dependency support); this is ${CMAKE_VERSION}")
endif()

# A few payloads live in different packages per format: RPM keeps the
# sensors3/otel stock configs and nd-mcp in the main package and the swagger
# files in the dashboard package, while the DEB layout groups them with their
# plugins (and swagger with the main package).
# The else arm is the historical DEB-shaped grouping; msi and bundle inherit it,
# which is inert (CPack does not run for either). A third real package format
# must turn this into an explicit dispatch, not lean on the else.
if(NETDATA_PACKAGE_KIND STREQUAL "rpm")
        set(NETDATA_SENSORS3_COMPONENT netdata)
        set(NETDATA_ND_MCP_COMPONENT netdata)
        set(NETDATA_OTEL_CONF_COMPONENT netdata)
        set(NETDATA_SWAGGER_COMPONENT dashboard)
else()
        set(NETDATA_SENSORS3_COMPONENT plugin-debugfs)
        set(NETDATA_ND_MCP_COMPONENT plugin-go)
        set(NETDATA_OTEL_CONF_COMPONENT plugin-otel)
        set(NETDATA_SWAGGER_COMPONENT netdata)
endif()


# Stack-trace, eBPF and journal-reader knobs. Declared after the plugin options
# above because their availability conditions read them.
cmake_dependent_option(ENABLE_LIBBACKTRACE "Use libbacktrace for stack traces in log output" True "OS_LINUX OR OS_WINDOWS" False)
mark_as_advanced(ENABLE_LIBBACKTRACE)
cmake_dependent_option(ENABLE_LIBUNWIND "Use libunwind for stack traces in log output" False "NOT ENABLE_LIBBACKTRACE" False)
mark_as_advanced(ENABLE_LIBUNWIND)

cmake_dependent_option(FORCE_LEGACY_LIBBPF "Force usage of libbpf 0.0.9 instead of the latest version." False "ENABLE_PLUGIN_EBPF" False)
mark_as_advanced(FORCE_LEGACY_LIBBPF)

cmake_dependent_option(ENABLE_NETDATA_JOURNAL_FILE_READER "Enable netdata's journal file reader implementation" False "ENABLE_PLUGIN_SYSTEMD_JOURNAL" False)

# Knobs whose only readers live inside a single module. They are declared here
# anyway: where a knob is read is a detail, where it is declared is the contract.
option(SQLITE_USE_GIT "Fetch SQLite sources via git clone instead of tarball" OFF)

# STRING rather than PATH on purpose: CACHE PATH resolves a relative value
# against the invocation directory. Takes precedence over SQLITE_USE_GIT.
set(NETDATA_SQLITE_SOURCE_DIR "" CACHE STRING
    "Path to an unpacked SQLite source tree to use instead of downloading one")
mark_as_advanced(NETDATA_SQLITE_SOURCE_DIR SQLITE_USE_GIT)

set(DASHBOARD_URL "https://app.netdata.cloud/agent.tar.gz" CACHE STRING
    "URL used to fetch the local agent dashboard code")

# Both were settable from the command line and declared nowhere, so neither
# appeared in ccmake and no search for the build's knobs could find them.
set(WEB_DIR "usr/share/netdata/web" CACHE STRING
    "Install-relative directory for the dashboard web files (Debian packages use var/lib/netdata/www)")

# STRING rather than PATH on purpose: PATH resolves a relative value against the
# directory cmake was invoked from, and the idiom this replaces passed any -D value
# through untouched.
set(NETDATA_TOPOLOGY_IP_INTEL_STOCK_DIR "" CACHE STRING
    "Directory holding prebuilt topology IP-intelligence stock data to ship")
mark_as_advanced(NETDATA_TOPOLOGY_IP_INTEL_STOCK_DIR)
