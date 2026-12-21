// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"


// Normalize a directory path for Win32/UCRT64 API use.
// Accepts both POSIX form (/c/...) and Windows-native form (C:\... or C:/...);
#if defined(OS_WINDOWS)
static char *nd_env_native_path_list(const char *src) {
    if(!src)
        return strdupz("");

    BUFFER *wb = buffer_create(0, NULL);
    const char *entry_start = src;
    bool first = true;

    while(true) {
        const char *separator = NULL;
        for(const char *p = entry_start; *p; p++) {
            if(*p == ';') {
                separator = p;
                break;
            }

            // A colon immediately after a drive letter belongs to C:/...;
            // every other colon is an MSYS/POSIX list separator.
            if(*p == ':' && !(p == entry_start + 1 && isalpha((unsigned char)entry_start[0]))) {
                separator = p;
                break;
            }
        }

        // entry_start always points into the NUL-terminated config/environment string.
        size_t entry_len = separator ? (size_t)(separator - entry_start) : strlen(entry_start); // NOSONAR (c:S5813)
        CLEAN_CHAR_P *entry = strndupz(entry_start, entry_len);
        char native[FILENAME_MAX + 1];
        os_translate_path(native, entry, sizeof(native));

        if(!first)
            buffer_strcat(wb, ";");
        buffer_strcat(wb, native);
        first = false;

        if(!separator)
            break;
        entry_start = separator + 1;
    }

    char *result = strdupz(buffer_tostring(wb));
    buffer_free(wb);
    return result;
}
#endif

// output is always C:/... with forward slashes.  Non-Windows: straight copy.
void nd_env_normalize_dir_path(const char *src, char *dst, size_t dst_size) {
    if (!dst || !dst_size) return;
    dst[0] = '\0';
    if (!src || !*src) return;

#if defined(OS_WINDOWS)
    // Translate package-relative POSIX paths (for example /etc/netdata)
    // before passing them to UCRT/Win32 filesystem calls.
    char translated_src[FILENAME_MAX + 1] = {0};
    os_translate_path(translated_src, src, sizeof(translated_src));
    src = translated_src;
    if (!*src)
        return;

    if (isalpha((unsigned char)src[0]) && src[1] == ':') {
        // Windows-native: upper-case drive, \ → /
        if (dst_size < 4) { dst[0] = '\0'; return; }
        dst[0] = (char)toupper((unsigned char)src[0]);
        dst[1] = ':';
        if (src[2] == '\0') {
            // Bare "C:" → "C:/" (drive-relative otherwise)
            dst[2] = '/'; dst[3] = '\0';
        } else {
            size_t i = 2, j = 2;
            for (; src[i] && j < dst_size - 1; i++, j++)
                dst[j] = (src[i] == '\\') ? '/' : src[i];
            dst[j] = '\0';
        }
    } else if (src[1] && isalpha((unsigned char)src[1]) && (src[2] == '/' || src[2] == '\0')) {
        // POSIX (/c/... or bare /c): extract drive letter, keep forward slashes.
        if (dst_size < 4) { dst[0] = '\0'; return; }
        dst[0] = (char)toupper((unsigned char)src[1]);
        dst[1] = ':';
        if (src[2] == '\0') {
            dst[2] = '/'; dst[3] = '\0';
        } else {
            strncpyz(dst + 2, src + 2, dst_size - 3);
        }
    } else {
        size_t i = 0;
        for (; i < dst_size - 1 && src[i]; i++)
            dst[i] = (src[i] == '\\') ? '/' : src[i];
        dst[i] = '\0';
    }
#else
    strncpyz(dst, src, dst_size - 1);
#endif
}

#if defined(OS_WINDOWS)
static void nd_env_set_required(const char *name, const char *value) {
    nd_setenv(name, value ? value : "", 1);

    const char *actual = getenv(name);
    // _putenv removes an empty variable on Windows; getenv() returning NULL is
    // therefore the expected representation of an intentionally empty value.
    if ((value && *value && !actual) || (actual && strcmp(actual, value ? value : "") != 0))
        fatal("Failed to publish required environment variable '%s'", name);
}
#endif

// Publish a directory to the plugin environment. On Windows the value must be
// the translated native path, because plugins hand it straight to Win32 file
// APIs, and the write is fail-closed: a plugin that silently receives no
// directory is worse than a startup failure.
static void nd_env_publish_dir(const char *env, const char *dir) {
    if (!env)
        return;

#if defined(OS_WINDOWS)
    char native_dir[FILENAME_MAX + 1];
    nd_env_normalize_dir_path(dir, native_dir, sizeof(native_dir));
    nd_env_set_required(env, native_dir);
#else
    nd_setenv(env, dir, 1);
#endif
}

#if defined(OS_WINDOWS)
// mkdir -p for Windows native paths (C:/foo/bar/baz).
// Walk every '/' separator and create each prefix, ignoring failures
// (the parent may already exist).  The drive root "X:" is skipped
// because mkdir on a bare drive letter always fails.
void mkdir_recursive(const char *native_path) {
    char tmp[FILENAME_MAX + 1];
    strncpyz(tmp, native_path, FILENAME_MAX);

    // Start after the drive root ("X:/") so we never call mkdir on "X:".
    char *walk_start = tmp;
    if (isalpha((unsigned char)tmp[0]) && tmp[1] == ':' && (tmp[2] == '/' || tmp[2] == '\0'))
        walk_start = tmp + 2;

    // If walk_start is already at '\0' (empty path or bare drive letter), there
    // are no intermediate components to create.  Skip the loop entirely so that
    // walk_start + 1 is never read — that byte is uninitialized for such inputs.
    if (!*walk_start)
        return;

    for (char *p = walk_start + 1; *p; p++) {
        if (*p == '/') {
            char saved = *p;
            *p = '\0';
            mkdir(tmp, 0775);  // ignore failure — may already exist
            *p = saved;
        }
    }
}
#endif

void verify_required_directory(const char *env, const char *dir, bool create_it, int perms) {
    errno_clear();

    // `perms` is only consulted when `create_it` is true and the directory
    // does not yet exist; mark it as intentionally unused otherwise so the
    // compiler and SonarQube S1172 do not flag the parameter on the
    // "verify-only" call sites (the majority of the call sites).
    (void)perms;

#if defined(OS_WINDOWS)
    // Accept both POSIX form (/c/...) and Windows-native form (C:\... or C:/...).
    // A bare "C:" (no trailing separator) is drive-relative on Windows — treat it
    // as the root by requiring at least a separator or end-of-string after "X:".
    bool is_absolute_path =
        (dir && dir[0] == '/') ||
        (dir && isalpha((unsigned char)dir[0]) && dir[1] == ':' &&
         (dir[2] == '\\' || dir[2] == '/' || dir[2] == '\0'));
#else
    bool is_absolute_path = (dir && dir[0] == '/');
#endif
    if (!dir || !is_absolute_path)
        fatal("Invalid directory path (must be an absolute path): '%s' (%s)", dir, env?env:"");

#if defined(OS_WINDOWS)
    char win_dir[FILENAME_MAX + 1];
    nd_env_normalize_dir_path(dir, win_dir, sizeof(win_dir));
    const char *native_dir = win_dir;
#else
    const char *native_dir = dir;
#endif

    bool dir_ok = (chdir(native_dir) == 0);

    if (!dir_ok && create_it) {
#if defined(OS_WINDOWS)
        // On Windows, the WiX installer only creates static content directories;
        // runtime directories like var/log/ may have no parent.  Create all
        // intermediate components before attempting the final mkdir.
        mkdir_recursive(native_dir);
#endif
        // Accept the case where mkdir_recursive already created the leaf.
        if (mkdir(native_dir, perms) == 0 || chdir(native_dir) == 0)
            dir_ok = true;
    }

    if (dir_ok) {
        nd_env_publish_dir(env, dir);
        return;
    }

    char path[PATH_MAX];
    strncpyz(path, native_dir, sizeof(path) - 1);
    struct stat st;

    char *p = path;
    while (*p) {
        if (p != path && *p == '/') {
            *p = '\0';

            errno_clear();
            if (stat(path, &st) == -1) {
                fatal("Required directory: '%s' (%s) - Missing or inaccessible component: '%s'",
                      dir, env?env:"", path);
            }

            if (!S_ISDIR(st.st_mode)) {
                fatal("Required directory: '%s' (%s) - Component '%s' exists but is not a directory.",
                      dir, env?env:"", path);
            }

            *p = '/';
        }
        p++;
    }

    if (stat(native_dir, &st) == -1) {
        fatal("Required directory: '%s' (%s) - Missing or inaccessible: '%s'",
              dir, env?env:"", native_dir);
    }

    if (!S_ISDIR(st.st_mode)) {
        fatal("Required directory: '%s' (%s) - '%s' exists but is not a directory.",
              dir, env?env:"", native_dir);
    }

    if (access(native_dir, R_OK | X_OK) == -1) {
        fatal("Required directory: '%s' (%s) - Insufficient permissions for: '%s'",
              dir, env?env:"", native_dir);
    }

    fatal("Required directory: '%s' (%s) - Failed",
          dir, env?env:"");
}

void set_environment_for_plugins_and_scripts(void) {
    {
        char b[16];
        snprintfz(b, sizeof(b) - 1, "%d", (int)nd_profile.update_every);
        nd_setenv("NETDATA_UPDATE_EVERY", b, 1);
    }

    nd_setenv("NETDATA_VERSION", NETDATA_VERSION, 1);
    nd_setenv("NETDATA_DYNCFG_RESTORE", "1", 1);
    nd_setenv("NETDATA_HOSTNAME", netdata_configured_hostname, 1);
    nd_setenv("NETDATA_HOST_PREFIX", netdata_configured_host_prefix, 1);
#ifdef OS_LINUX
    // A failed prefix check clears the runtime path. Never use that fallback for JVM discovery.
    const char *host_prefix = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "host access prefix", "");
    bool local_host = !*host_prefix;
#if defined(__x86_64__) && !defined(__ILP32__)
    int jvm_default = local_host ? CONFIG_BOOLEAN_YES : CONFIG_BOOLEAN_NO;
#else
    int jvm_default = CONFIG_BOOLEAN_NO;
#endif
    bool jvm_enabled = inicfg_get_boolean(&netdata_config, "plugin:apps", "jvm", jvm_default);
    // Older apps.plugin versions reject unknown command options during a rolling upgrade.
    nd_setenv("NETDATA_APPS_JVM", local_host && jvm_enabled ? "yes" : "no", 1);
#endif

    verify_required_directory("NETDATA_CONFIG_DIR", netdata_configured_user_config_dir, false, 0);
    // Same directory as NETDATA_CONFIG_DIR above, so it needs no second
    // existence check — but it must be published through the same path, or
    // Windows plugins receive the untranslated POSIX form.
    nd_env_publish_dir("NETDATA_USER_CONFIG_DIR", netdata_configured_user_config_dir);
    verify_required_directory("NETDATA_STOCK_CONFIG_DIR", netdata_configured_stock_config_dir, false, 0);
    verify_required_directory("NETDATA_STOCK_DATA_DIR", netdata_configured_stock_data_dir, false, 0);
    verify_required_directory("NETDATA_PLUGINS_DIR", netdata_configured_primary_plugins_dir, false, 0);
    verify_required_directory("NETDATA_WEB_DIR", netdata_configured_web_dir, false, 0);
    verify_required_directory("NETDATA_CACHE_DIR", netdata_configured_cache_dir, true, 0775);
    verify_required_directory("NETDATA_LIB_DIR", netdata_configured_varlib_dir, true, 0775);
    verify_required_directory("NETDATA_LOG_DIR", netdata_configured_log_dir, true, 0775);
    verify_required_directory("CLAIMING_DIR", netdata_configured_cloud_dir, true, 0770);

    {
        BUFFER *user_plugins_dirs = buffer_create(FILENAME_MAX, NULL);

        for (size_t i = 1; i < PLUGINSD_MAX_DIRECTORIES && plugin_directories[i]; i++) {
            if (i > 1)
                buffer_strcat(user_plugins_dirs, " ");
            buffer_strcat(user_plugins_dirs, plugin_directories[i]);
        }

        nd_setenv("NETDATA_USER_PLUGINS_DIRS", buffer_tostring(user_plugins_dirs), 1);

        buffer_free(user_plugins_dirs);
    }

    const char *default_port = inicfg_get(&netdata_config, CONFIG_SECTION_WEB, "default port", NULL);
    int clean = 0;
    if (!default_port) {
        default_port = strdupz("19999");
        clean = 1;
    }

    nd_setenv("NETDATA_LISTEN_PORT", default_port, 1);
    if (clean)
        freez((char *)default_port);

    // set the path we need
    char path[4096];
    const char *p = getenv("PATH");
    if (!p) p = "/bin:/usr/bin";
    snprintfz(path, sizeof(path), "%s:%s", p, "/sbin:/usr/sbin:/usr/local/bin:/usr/local/sbin");
    const char *configured_path = inicfg_get_path_list(&netdata_config, CONFIG_SECTION_ENV_VARS, "PATH", path);
#if defined(OS_WINDOWS)
    CLEAN_CHAR_P *native_path = nd_env_native_path_list(configured_path);
    nd_env_set_required("PATH", native_path);
#else
    setenv("PATH", configured_path, 1);
#endif

    // python options
    p = getenv("PYTHONPATH");
    if (!p) p = "";
    const char *configured_pythonpath = inicfg_get_path_list(&netdata_config, CONFIG_SECTION_ENV_VARS, "PYTHONPATH", p);
#if defined(OS_WINDOWS)
    CLEAN_CHAR_P *native_pythonpath = nd_env_native_path_list(configured_pythonpath);
    nd_env_set_required("PYTHONPATH", native_pythonpath);
#else
    setenv("PYTHONPATH", configured_pythonpath, 1);
#endif

    // disable buffering for python plugins
    setenv("PYTHONUNBUFFERED", "1", 1);

    // switch to standard locale for plugins
    setenv("LC_ALL", "C", 1);
}
