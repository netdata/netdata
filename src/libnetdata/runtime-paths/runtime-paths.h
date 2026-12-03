// SPDX-License-Identifier: GPL-3.0-or-later
//
// Process-wide configuration values resolved at netdata startup.
//
// libnetdata owns these globals. They start at compile-time defaults
// (from build/config.h) and are re-resolved against netdata_config by
// nd_runtime_paths_load_directories_from_inicfg() and
// nd_runtime_paths_load_hostname_from_inicfg(), which the daemon
// startup path invokes once after the config is loaded. On Windows they are
// first seeded from the install prefix by
// nd_windows_detect_prefix_and_override_paths(). Callers must
// not assign to these variables directly; use the loaders declared
// below.

#ifndef NETDATA_RUNTIME_PATHS_H
#define NETDATA_RUNTIME_PATHS_H

extern const char *netdata_configured_hostname;
extern const char *netdata_configured_user_config_dir;
extern const char *netdata_configured_stock_config_dir;
extern const char *netdata_configured_stock_data_dir;
extern const char *netdata_configured_log_dir;
extern const char *netdata_configured_primary_plugins_dir;
extern const char *netdata_configured_web_dir;
extern const char *netdata_configured_cache_dir;
extern const char *netdata_configured_varlib_dir;
extern const char *netdata_configured_cloud_dir;
extern const char *netdata_configured_home_dir;
extern const char *netdata_configured_host_prefix;

// Re-resolve the directory globals from the loaded netdata_config.
// Values absent from the config keep their compile-time defaults.
// Idempotent.
void nd_runtime_paths_load_directories_from_inicfg(void);

// Re-resolve host_prefix and hostname from netdata_config.
// host_prefix is loaded first because os_hostname uses it.
// Idempotent.
void nd_runtime_paths_load_hostname_from_inicfg(void);

#if defined(OS_WINDOWS)
// Returns a newly allocated install prefix derived from the running binary when
// it has the expected package layout, or NULL when discovery is not safe.
char *nd_windows_detect_install_prefix(void);

// Returns a newly allocated prefix after stripping the final three components
// from an executable path. This does not validate the package layout.
char *nd_windows_install_prefix_from_executable_path(const char *executable_path);

// Overrides runtime prefix discovery only for the in-process Windows unit test.
void nd_windows_set_install_prefix_for_unittest(const char *install_prefix);

// Derive the install prefix from the running binary path and override all
// netdata_configured_* directory globals to their correct installed locations.
// Must be called before netdata_main() so that config loading and chdir()
// use the real install tree rather than the compile-time staging paths.
// If the install prefix cannot be detected, the globals keep their compile-time
// defaults, resolved later below NETDATA_WINDOWS_PATH_PREFIX.
void nd_windows_detect_prefix_and_override_paths(void);
#endif

#endif // NETDATA_RUNTIME_PATHS_H
