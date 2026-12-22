// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// Windows creates these keys when installed updates need a restart, and removes them at the next boot.
static const char *reboot_required_keys[] = {
    // Component Based Servicing: updates, roles and features staged for the next boot
    "SOFTWARE\\Microsoft\\Windows\\CurrentVersion\\Component Based Servicing\\RebootPending",

    // Windows Update: updates it installed that need a restart
    "SOFTWARE\\Microsoft\\Windows\\CurrentVersion\\WindowsUpdate\\Auto Update\\RebootRequired",
};

int do_GetRebootRequired(int update_every, usec_t dt __maybe_unused)
{
    static RRDSET *st = NULL;
    static RRDDIM *rd_not_required = NULL;
    static RRDDIM *rd_required = NULL;
    if (!st) {
        st = rrdset_create_localhost(
            "system",
            "post_update_reboot_status",
            NULL,
            "uptime",
            NULL,
            "Post-Update Reboot Status",
            "status",
            PLUGIN_WINDOWS_NAME,
            "GetRebootRequired",
            NETDATA_CHART_PRIO_SYSTEM_REBOOT_REQUIRED,
            update_every,
            RRDSET_TYPE_LINE);

        // Same order as the Linux chart: the dashboard colours dimensions by position.
        rd_not_required = rrddim_add(st, "not_required", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        rd_required = rrddim_add(st, "required", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    }

    bool required = false;
    bool unknown = false;

    for (size_t i = 0; i < _countof(reboot_required_keys); i++) {
        HKEY key;
        LSTATUS ret = RegOpenKeyExA(
            HKEY_LOCAL_MACHINE, reboot_required_keys[i], 0, KEY_QUERY_VALUE | KEY_WOW64_64KEY, &key);
        if (ret == ERROR_SUCCESS) {
            RegCloseKey(key);
            required = true;
        } else if (ret != ERROR_FILE_NOT_FOUND && ret != ERROR_PATH_NOT_FOUND) {
            // For example access denied, when the service account cannot read the key: not the same as absent.
            // One limiter per key, so a failure on one key does not hide a failure on the other. last_logged starts
            // one interval back, so the first failure is logged even in the first hour after boot.
            static ERROR_LIMIT erl[] = {
                {.spinlock = SPINLOCK_INITIALIZER, .log_every = 3600, .last_logged = -3600},
                {.spinlock = SPINLOCK_INITIALIZER, .log_every = 3600, .last_logged = -3600},
            };
            _Static_assert(_countof(erl) == _countof(reboot_required_keys), "one limiter per key");
            nd_log_limit(
                &erl[i],
                NDLS_COLLECTORS,
                NDLP_ERR,
                "GetRebootRequired: cannot open HKLM\\%s, error %ld",
                reboot_required_keys[i],
                (long)ret);
            unknown = true;
        }
    }

    // Either key existing is enough. Without one, a key that could not be read leaves the status unknown: both
    // dimensions are 0, and the alert treats that as undefined rather than "not required". Unlike a gap, the zeros
    // also reach a parent through streaming.
    bool not_required = !required && !unknown;
    rrddim_set_by_pointer(st, rd_not_required, not_required ? 1 : 0);
    rrddim_set_by_pointer(st, rd_required, required ? 1 : 0);
    rrdset_done(st);

    return 0;
}
