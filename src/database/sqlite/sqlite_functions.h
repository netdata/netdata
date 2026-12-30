// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_SQLITE_FUNCTIONS_H
#define NETDATA_SQLITE_FUNCTIONS_H

#include "database/rrd.h"
#include "sqlite3.h"

#define SQLITE_BIND_FAIL(label, rc)                                                                                    \
    do {                                                                                                               \
        if ((rc) != SQLITE_OK)                                                                                         \
            goto label;                                                                                                \
    } while (0)

#define REPORT_BIND_FAIL(res, param)                                                                                   \
    do {                                                                                                               \
        if (unlikely((param))) {                                                                                       \
            const char *failed_param = sqlite3_bind_parameter_name((res), (param));                                    \
            nd_log(                                                                                                    \
                NDLS_DAEMON,                                                                                           \
                NDLP_ERR,                                                                                              \
                "Failed to bind parameter %d (%s) in %s",                                                              \
                (param),                                                                                               \
                failed_param ? failed_param : "?",                                                                     \
                __FUNCTION__);                                                                                         \
        }                                                                                                              \
    } while (0)

#define SQLITE_FINALIZE(res)                                                                                           \
    do {                                                                                                               \
        if ((res)) {                                                                                                   \
            int _rc = sqlite3_finalize((res));                                                                         \
            if (_rc != SQLITE_OK) {                                                                                    \
                nd_log(NDLS_DAEMON, NDLP_ERR, "SQLite statement finalize in %s returned rc=%d (%s)",                 \
                       __FUNCTION__, _rc, sqlite3_errstr(_rc));                                                        \
            }                                                                                                          \
        }                                                                                                              \
    } while (0)

#define SQLITE_RESET(res)                                                                                              \
    do {                                                                                                               \
        if ((res)) {                                                                                                   \
            int _rc = sqlite3_reset((res));                                                                            \
            if (_rc != SQLITE_OK) {                                                                                    \
                nd_log(NDLS_DAEMON, NDLP_ERR, "SQLite statement reset in %s returned rc=%d (%s)",                    \
                       __FUNCTION__, _rc, sqlite3_errstr(_rc));                                                        \
            }                                                                                                          \
        }                                                                                                              \
    } while (0)

#define REQUIRE_DB(db)                                                                                                 \
    ({                                                                                                                 \
        if (unlikely(!(db))) {                                                                                         \
            if (default_rrd_memory_mode == RRD_DB_MODE_DBENGINE)                                                       \
                error_report("Database has not been initialized in %s", __FUNCTION__);                                 \
        }                                                                                                              \
        (db) != NULL;                                                                                                  \
    })

extern bool sqlite_databases_closed;
#define REQUIRE_HEALTH_DB_OPEN()                                                                                       \
    (!__atomic_load_n(&sqlite_databases_closed, __ATOMIC_ACQUIRE))

#define PREPARE_COMPILED_STATEMENT(db, sql, stmt_ptr)                                                                  \
    ({                                                                                                                 \
        bool _ret = true;                                                                                              \
        if ((!*(stmt_ptr))) {                                                                                          \
            int _rc = prepare_statement((db), (sql), stmt_ptr);                                                        \
            if (_rc != SQLITE_OK) {                                                                                    \
                internal_error(true, "Failed to prepare statement \"%s\", rc=%d in %s", (sql), _rc, __FUNCTION__);     \
                nd_log(NDLS_DAEMON, NDLP_ERR, "Failed to prepare statement, rc=%d in %s", _rc, __FUNCTION__);          \
            }                                                                                                          \
            _ret = (_rc == SQLITE_OK);                                                                                 \
        }                                                                                                              \
        _ret;                                                                                                          \
    })

#define PREPARE_STATEMENT(db, sql, stmt_ptr)                                                                           \
    ({                                                                                                                 \
        int _rc = simple_prepare_statement((db), (sql), stmt_ptr);                                                     \
        if (_rc != SQLITE_OK) {                                                                                        \
            internal_error(true, "Failed to prepare statement \"%s\", rc=%d in %s", (sql), _rc, __FUNCTION__);         \
            nd_log(NDLS_DAEMON, NDLP_ERR, "Failed to prepare statement, rc=%d in %s", _rc, __FUNCTION__);              \
        }                                                                                                              \
        _rc == SQLITE_OK;                                                                                              \
    })

// Acquire a statement either from the caller's per-thread compiled slot (cached: prepared once, registered in the
// thread's statement pool, reset on release) or as a one-shot statement (finalized on release). The caller owns the
// `static __thread sqlite3_stmt *` slot and MUST pass the same `cached` value to SQLITE_RELEASE_STATEMENT.
#define SQLITE_ACQUIRE_STATEMENT(cached, db, sql, compiled_ptr, stmt_ptr)                                              \
    ({                                                                                                                 \
        bool _ok;                                                                                                      \
        if ((cached)) {                                                                                                \
            _ok = PREPARE_COMPILED_STATEMENT(db, sql, compiled_ptr);                                                   \
            *(stmt_ptr) = _ok ? *(compiled_ptr) : NULL;                                                                \
        } else                                                                                                         \
            _ok = PREPARE_STATEMENT(db, sql, stmt_ptr);                                                                \
        _ok;                                                                                                           \
    })

#define SQLITE_RELEASE_STATEMENT(cached, res)                                                                          \
    do {                                                                                                               \
        if ((cached))                                                                                                  \
            SQLITE_RESET(res);                                                                                         \
        else                                                                                                           \
            SQLITE_FINALIZE(res);                                                                                      \
    } while (0)

#define SQL_MAX_RETRY (100)
#define SQLITE_INSERT_DELAY (10)        // Insert delay in case of lock
#define SQLITE_BUSY_DELAY_MS (30)          // Busy timeout delay

SQLITE_API int sqlite3_step_monitored(sqlite3_stmt *stmt);
SQLITE_API int sqlite3_exec_monitored(
    sqlite3 *db,                               /* An open database */
    const char *sql,                           /* SQL to be evaluated */
    int (*callback)(void*,int,char**,char**),  /* Callback function */
    void *data,                                /* 1st argument to callback */
    char **errmsg                              /* Error msg written here */
    );

// Initialization and shutdown
int init_database_batch(sqlite3 *database, const char *batch[], const char *description);
int configure_sqlite_database(sqlite3 *database, int target_version, const char *description);

// Helpers
int bind_text_null(sqlite3_stmt *res, int position, const char *text, bool can_be_null);
int prepare_statement(sqlite3 *database, const char *query, sqlite3_stmt **statement);
int simple_prepare_statement(sqlite3 *database, const char *query, sqlite3_stmt **statement);
void finalize_self_prepared_sql_statements();
void finalize_all_prepared_sql_statements();

// The SQLite teardown latch. Set it from any shutdown path that stops waiting for a SQLite
// user instead of proving it finished, or that has no time left to close the databases; every
// teardown entry point (ml_fini(), sqlite_close_databases(), sqlite_library_shutdown()) then skips
// its destruction and leaks
// deliberately. One-way within a library lifetime: nothing clears it during a shutdown, and
// only sqlite_library_init() re-arms it (which in practice means the -W unittest drivers, the
// sole place the library is re-initialized in one process). See the contract at the top of
// sqlite_functions.c.
void sqlite_mark_teardown_unsafe(const char *reason);
bool sqlite_teardown_is_unsafe(void);
const char *sqlite_teardown_unsafe_reason(void);

int execute_insert(sqlite3_stmt *res);
int db_execute(sqlite3 *database, const char *cmd, int *sqlite_rc);

// Why a database initialization step failed, captured where it failed, before anything else touches the connection.
// Startup reports it in the fatal message and the status file. It holds no SQL text and no paths.
typedef enum {
    SQLITE_INIT_RECOVERY_NONE = 0,      // not a corruption error
    SQLITE_INIT_RECOVERY_REQUESTED,     // the .recover (CORRUPT) or .delete (NOTADB) marker was created
    SQLITE_INIT_RECOVERY_NOT_MARKED,    // corruption error, but no marker was created
} SQLITE_INIT_RECOVERY;

typedef struct sqlite_init_failure {
    const char *stage;                  // static string, e.g. "meta_open", "meta_config"; NULL = nothing recorded
    char statement[48];                 // the PRAGMA name, or the statement index in the batch
    int rc;                             // the code the failing call returned
    int extended_rc;                    // sqlite3_extended_errcode() of the connection
    int os_errno;                       // sqlite3_system_errno() of the connection, 0 = none; a GetLastError() code on Windows
    SQLITE_INIT_RECOVERY recovery;
} SQLITE_INIT_FAILURE;

// The last failure recorded by this thread (init_database_batch() records every failing statement).
void sqlite_init_failure_clear(void);
void sqlite_init_failure_record(sqlite3 *database, const char *stage, const char *statement, int rc);
void sqlite_init_failure_get(SQLITE_INIT_FAILURE *dst);
void sqlite_init_failure_format(const SQLITE_INIT_FAILURE *f, char *dst, size_t dst_size);

void sql_drop_table(const char *table);
void sqlite_now_usec(sqlite3_context *context, int argc, sqlite3_value **argv);

uint64_t sqlite_get_db_space(sqlite3 *db);

int get_free_page_count(sqlite3 *database);
int get_database_page_count(sqlite3 *database);

// Return a pointer to the UUID blob stored in column iCol when the current row
// contains a BLOB with exactly sizeof(nd_uuid_t) bytes. The caller must pass a
// valid statement positioned on a row. The returned pointer refers to
// SQLite-owned memory and is only valid until the statement is stepped, reset,
// or finalized. Returns NULL for NULL, non-BLOB, or malformed values.
static inline const nd_uuid_t *sqlite3_column_uuid_ptr(sqlite3_stmt *res, int iCol) {
    if (sqlite3_column_type(res, iCol) != SQLITE_BLOB)
        return NULL;

    const void *uuid = sqlite3_column_blob(res, iCol);
    if (!uuid || sqlite3_column_bytes(res, iCol) != sizeof(nd_uuid_t))
        return NULL;

    return (const nd_uuid_t *)uuid;
}

// Copy the UUID stored in column iCol into dst. The caller must pass a valid
// statement positioned on a row and a writable destination UUID buffer.
// Returns true on success, false when the column does not contain a valid UUID blob.
static inline bool sqlite3_column_uuid_copy(sqlite3_stmt *res, int iCol, nd_uuid_t dst) {
    const nd_uuid_t *uuid = sqlite3_column_uuid_ptr(res, iCol);
    if (!uuid)
        return false;

    uuid_copy(dst, *uuid);
    return true;
}

// Convert the UUID stored in column iCol to lowercase text in out. The caller
// must pass a valid statement positioned on a row and a writable buffer large
// enough for UUID_STR_LEN bytes. Returns true on success, false when the column
// does not contain a valid UUID blob.
static inline bool sqlite3_column_uuid_unparse_lower(sqlite3_stmt *res, int iCol, char *out) {
    const nd_uuid_t *uuid = sqlite3_column_uuid_ptr(res, iCol);
    if (!uuid)
        return false;

    uuid_unparse_lower(*uuid, out);
    return true;
}

int sqlite_library_init(void);
void sqlite_library_shutdown(void);

void sql_close_database(sqlite3 *database, const char *database_name);
void sql_close_thread_db_safe(sqlite3 **database);
void sqlite_close_databases(void);
sqlite3 *sqlite_unittest_open_without_dqs(const char *test_name, const char *fixture_sql);
int sqlite_lease_unittest(void);
// Runs the real sqlite_close_databases() and sqlite_library_shutdown(): it MUST be the last SQLite work of its
// process (the end of -W unittest, or -W sqlite-lease-test).
int sqlite_lease_teardown_unittest(void);
uint64_t get_total_database_space(void);
int sqlite_release_memory(int bytes);
#endif //NETDATA_SQLITE_FUNCTIONS_H
