// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"

// Upper bound for a dyncfg payload loaded from disk. Payloads are configuration
// documents (normally a few KB); anything beyond this is treated as a corrupt or
// oversized file. Mirrors MAX_SETTINGS_SIZE_BYTES used for settings payloads, so
// a bad file cannot force an unbounded heap allocation (mallocz fatals on OOM).
#define DYNCFG_MAX_PAYLOAD_SIZE (20 * 1024 * 1024)

// Filename escaping is not injective (':' and the literal "%3A" collide).
// Reserve both the on-disk name and the canonical name. Keep historical names
// in place so a scan can never rename over another, possibly unreadable record.
static struct {
    DICTIONARY *paths;
    bool incomplete;
} inventory;

struct file_owner {
    const char *id;
    const char *alias;
    // Atomic after startup: IDs that escape to one name do not share a guard.
    bool unsafe;
    bool pending; // the name is reserved, but nothing is saved yet
};

static void file_owner_insert(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    struct file_owner *owner = value;
    owner->id = strdupz(owner->id);
    if(owner->alias)
        owner->alias = strdupz(owner->alias);
}

static void file_owner_delete(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    struct file_owner *owner = value;
    freez((void *)owner->id);
    freez((void *)owner->alias);
}

void dyncfg_files_shutdown(void) {
    if(inventory.paths)
        dictionary_destroy(inventory.paths);
    inventory.paths = NULL;
    inventory.incomplete = false;
}

static char *canonical_name(const char *id) {
    CLEAN_CHAR_P *escaped = dyncfg_escape_id_for_filename(id);
    size_t size = strlen(escaped) + sizeof(".dyncfg");
    char *name = mallocz(size);
    snprintf(name, size, "%s.dyncfg", escaped);
    return name;
}

// Startup only. An unreadable entry still owns its path. Any second claim
// poisons the shared path regardless of readdir order.
static void inventory_claim(const char *name, const char *id, const char *alias, bool unsafe) {
    struct file_owner *owner = dictionary_get(inventory.paths, name);
    if(owner) {
        owner->unsafe = true;
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: conflicting saved configurations for '%s'", name);
        return;
    }

    struct file_owner claim = {.id = id, .alias = alias, .unsafe = unsafe};
    dictionary_set(inventory.paths, name, &claim, sizeof(claim));
}

static void inventory_record(const char *name, const char *id, bool unsafe) {
    if(!id) {
        inventory_claim(name, "", NULL, true);
        // Older agents may have used the literal ID as the filename.
        CLEAN_CHAR_P *raw = strndupz(name, strlen(name) - strlen(".dyncfg"));
        CLEAN_CHAR_P *escaped = canonical_name(raw);
        if(strcmp(name, escaped))
            inventory_claim(escaped, "", NULL, true);
        return;
    }

    CLEAN_CHAR_P *canonical = canonical_name(id);
    bool alias = strcmp(canonical, name) != 0;
    inventory_claim(canonical, id, alias ? name : NULL, unsafe);
    if(alias)
        inventory_claim(name, id, NULL, unsafe);
}

// The node owner serializes mutations for one ID. Claiming a new path in
// the dictionary also excludes a simultaneous save for a different ID that
// escapes to the same name. Never hold a dictionary lock across file I/O.
static bool file_target(const char *id, const char *canonical, char **name, bool *create) {
    if(inventory.incomplete)
        return false;

    const DICTIONARY_ITEM *item = inventory.paths ? dictionary_get_and_acquire_item(inventory.paths, canonical) : NULL;
    if(!item && create && inventory.paths) {
        struct file_owner claim = {.id = id, .pending = true};
        item = dictionary_set_and_acquire_item(inventory.paths, canonical, &claim, sizeof(claim));
        if(!item)
            return false;
        *create = true;
    }

    if(!item)
        return true;

    const struct file_owner *owner = dictionary_acquired_item_value(item);
    bool safe = !__atomic_load_n(&owner->unsafe, __ATOMIC_RELAXED) && !strcmp(owner->id, id);
    if(safe && owner->alias) {
        const DICTIONARY_ITEM *alias = dictionary_get_and_acquire_item(inventory.paths, owner->alias);
        const struct file_owner *other = alias ? dictionary_acquired_item_value(alias) : NULL;
        safe = other && !__atomic_load_n(&other->unsafe, __ATOMIC_RELAXED) && !strcmp(other->id, id);
        dictionary_acquired_item_release(inventory.paths, alias);
    }
    if(safe && name)
        *name = strdupz(owner->alias ? owner->alias : canonical);
    dictionary_acquired_item_release(inventory.paths, item);
    return safe;
}

bool dyncfg_file_unsafe(const char *id) {
    CLEAN_CHAR_P *canonical = canonical_name(id);
    return !file_target(id, canonical, NULL, NULL);
}

// The optional saves counter is not evidence that a record is absent.
bool dyncfg_file_present(const char *id) {
    if(!inventory.paths)
        return false;
    CLEAN_CHAR_P *canonical = canonical_name(id);
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(inventory.paths, canonical);
    if(!item)
        return false;
    const struct file_owner *owner = dictionary_acquired_item_value(item);
    bool present = !__atomic_load_n(&owner->pending, __ATOMIC_RELAXED) && !strcmp(owner->id, id);
    dictionary_acquired_item_release(inventory.paths, item);
    return present;
}

static bool file_path(char *filename, size_t size, const char *name) {
    int len = snprintf(filename, size, "%s/%s", dyncfg_globals.dir, name);
    if(len < 0 || (size_t)len >= size) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: saved configuration path is too long");
        return false;
    }
    return true;
}

// Call it right after the failure: it logs errno. A failed save logs its first error only.
static bool save_error(const char *action, const char *filename) {
    nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: cannot %s '%s'", action, filename);
    return false;
}

// Keeps the owner, the group and the owner's permission bits. ACLs are not copied.
// Job payloads are submitted by users and routinely carry credentials (database passwords, SNMP communities,
// API tokens): a record saved group or world readable by an older agent becomes private when it is replaced.
static bool copy_access(int fd, const struct stat *old) {
    struct stat st;
    if(fstat(fd, &st) != 0)
        return false;
    if((st.st_uid != old->st_uid || st.st_gid != old->st_gid) && fchown(fd, old->st_uid, old->st_gid) != 0)
        return false;
    return fchmod(fd, old->st_mode & 0700) == 0;
}

// Always closes fp. Success means the complete record reached the storage.
static bool write_record(FILE *fp, const char *filename, const char *id, const DYNCFG *df,
                         const struct dyncfg_saved_state *state, const struct stat *old) {
    fprintf(fp, "version=%zu\n", DYNCFG_VERSION);
    fprintf(fp, "id=%s\n", id);

    if(df->template)
        fprintf(fp, "template=%s\n", string2str(df->template));

    char uuid_str[UUID_COMPACT_STR_LEN];
    uuid_unparse_lower_compact(df->host_uuid.uuid, uuid_str);
    fprintf(fp, "host=%s\n", uuid_str);

    fprintf(fp, "path=%s\n", string2str(df->path));
    fprintf(fp, "type=%s\n", dyncfg_id2type(df->type));

    fprintf(fp, "source_type=%s\n", dyncfg_id2source_type(state->source_type));
    fprintf(fp, "source=%s\n", string2str(state->source));

    fprintf(fp, "created=%"PRIu64"\n", state->created_ut);
    fprintf(fp, "modified=%"PRIu64"\n", state->modified_ut);
    fprintf(fp, "sync=%s\n", df->sync ? "true" : "false");
    fprintf(fp, "user_disabled=%s\n", state->user_disabled ? "true" : "false");
    fprintf(fp, "saves=%"PRIu32"\n", state->saves);

    fprintf(fp, "cmds=");
    dyncfg_cmds2fp(df->cmds, fp);
    fprintf(fp, "\n");

    if(state->payload && buffer_strlen(state->payload) > 0) {
        fprintf(fp, "content_type=%s\n", content_type_id2string(state->payload->content_type));
        fprintf(fp, "content_length=%zu\n", buffer_strlen(state->payload));
        fprintf(fp, "---\n");
        fwrite(buffer_tostring(state->payload), 1, buffer_strlen(state->payload), fp);
    }

    bool ok = true;
    if(ferror(fp) || fflush(fp) != 0)
        ok = save_error("write", filename);
    else if(old && !copy_access(fileno(fp), old))
        ok = save_error("keep the owner, the group and the permissions of", filename);
    else if(fsync(fileno(fp)) != 0)
        ok = save_error("write", filename);

    if(fclose(fp) != 0 && ok)
        ok = save_error("write", filename);
    return ok;
}

static bool remove_temporary(const char *filename) {
    if(unlink(filename) == 0)
        return true;
    nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: cannot remove temporary file '%s'", filename);
    return false;
}

// Never overwrite a record the inventory does not know, or a dangling symlink.
// On failure, errno tells why.
static bool name_is_free(const char *filename) {
    struct stat st;
    if(lstat(filename, &st) == 0) {
        errno = EEXIST;
        return false;
    }
    return errno == ENOENT;
}

// The name must not depend on the ID, which can use all of NAME_MAX, or
// end in ".dyncfg", so that a scan ignores what a crash leaves behind.
static char *temporary_name(const char *target) {
    ND_UUID uuid;
    char unique[UUID_COMPACT_STR_LEN], tmp[PATH_MAX];
    uuid_generate_random(uuid.uuid);
    uuid_unparse_lower_compact(uuid.uuid, unique);
    int len = snprintf(tmp, sizeof(tmp), "%.*s/.dyncfg-%s", (int)(strrchr(target, '/') - target), target, unique);
    if(len < 0 || (size_t)len >= sizeof(tmp)) {
        errno = ENAMETOOLONG;
        return NULL;
    }
    return strdupz(tmp);
}

// Resolves symlinks, so that the link survives and its target is replaced.
// rename() needs access only to the directory: keep refusing a record that
// the Agent cannot write. On failure, errno tells if the record is missing.
static bool find_record(const char *filename, char target[PATH_MAX], struct stat *st) {
    if(!realpath(filename, target))
        return false;
    int fd = open(target, O_WRONLY | O_CLOEXEC | O_NONBLOCK);
    if(fd == -1)
        return false;
    int error = 0;
    if(fstat(fd, st) != 0)
        error = errno;
    else if(!S_ISREG(st->st_mode))
        error = EINVAL;
    close(fd);
    errno = error;
    return !error;
}

// Private from the start, whatever the umask: see copy_access()
static char *write_temporary(const char *target, const struct stat *old, const char *id, const DYNCFG *df,
                             const struct dyncfg_saved_state *state) {
    CLEAN_CHAR_P *tmp = temporary_name(target);
    int fd = tmp ? open(tmp, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600) : -1;
    if(fd == -1) {
        save_error("create a temporary file for", target);
        return NULL;
    }

    FILE *fp = fdopen(fd, "wb");
    if(!fp) {
        save_error("create a temporary file for", target);
        close(fd);
    }
    else if(write_record(fp, target, id, df, state, old)) {
        char *ret = tmp;
        tmp = NULL;
        return ret;
    }
    remove_temporary(tmp);
    return NULL;
}

// Gives a temporary file a name that must be free. rename() would replace a
// file that appears after the check, so it is only for storage without hard
// links. linkat() does not follow a record that is a symlink.
static bool move_to_free_name(const char *tmp, const char *target) {
#ifndef OS_WINDOWS
    if(linkat(AT_FDCWD, tmp, AT_FDCWD, target, 0) == 0) {
        remove_temporary(tmp);
        return true;
    }
    if(errno == EEXIST)
        return false;
#endif
    return name_is_free(target) && os_rename(tmp, target) == 0;
}

// A change to a saved record in two steps. Everything likely to fail happens
// in the first, before the record changes. The caller must then commit or abort.
struct dyncfg_file_edit {
    char *canonical;
    char *name;         // the tracked name of the record, NULL when there is none
    char *target;       // the file to replace, create or delete
    char *tmp;          // the complete new record, or the old one moved aside
    bool remove;
    bool create;
    bool claimed;
    uint32_t saves;
    usec_t created_ut;
    usec_t modified_ut;
};

static void file_edit_free(struct dyncfg_file_edit *edit) {
    freez(edit->canonical);
    freez(edit->name);
    freez(edit->target);
    freez(edit->tmp);
    freez(edit);
}

struct dyncfg_file_edit *dyncfg_file_prepare_save(const char *id, const DYNCFG *df) {
    if(df->dyncfg.invalid_payload)
        return NULL;

    CLEAN_CHAR_P *canonical = canonical_name(id);
    CLEAN_CHAR_P *name = NULL;
    bool claimed = false;
    if(!file_target(id, canonical, &name, &claimed))
        return NULL;

    struct dyncfg_saved_state state = df->dyncfg;
    state.modified_ut = now_realtime_usec();
    if(!state.created_ut)
        state.created_ut = state.modified_ut;
    state.saves++;

    char filename[PATH_MAX], target[PATH_MAX];
    char *tmp = NULL;
    bool create = false;
    if(file_path(filename, sizeof(filename), name ? name : canonical)) {
        struct stat old;
        if(!claimed && find_record(filename, target, &old))
            tmp = write_temporary(target, &old, id, df, &state);
        else if(claimed || errno == ENOENT) { // new, or removed by hand since the last save
            create = true;
            strncpyz(target, filename, sizeof(target) - 1);
            if(name_is_free(target))
                tmp = write_temporary(target, NULL, id, df, &state);
            else
                save_error("create", target);
        }
        else
            save_error("open for writing", filename);
    }

    if(!tmp) {
        if(claimed)
            dictionary_del(inventory.paths, canonical);
        return NULL;
    }

    struct dyncfg_file_edit *edit = callocz(1, sizeof(*edit));
    *edit = (struct dyncfg_file_edit){
        .canonical = canonical,
        .target = strdupz(target),
        .tmp = tmp,
        .create = create,
        .claimed = claimed,
        .saves = state.saves,
        .created_ut = state.created_ut,
        .modified_ut = state.modified_ut,
    };
    canonical = NULL;
    return edit;
}

// Moves the record aside. It stays in the inventory until the commit.
struct dyncfg_file_edit *dyncfg_file_prepare_delete(const char *id) {
    CLEAN_CHAR_P *canonical = canonical_name(id);
    CLEAN_CHAR_P *name = NULL;
    char filename[PATH_MAX];
    if(!file_target(id, canonical, &name, NULL) ||
       !file_path(filename, sizeof(filename), name ? name : canonical))
        return NULL;

    CLEAN_CHAR_P *tmp = NULL;
    if(!name_is_free(filename)) {
        if(inventory.paths && !name)
            return NULL;
        // rename() also moves directories
        struct stat st;
        if(lstat(filename, &st) == 0 && S_ISDIR(st.st_mode)) {
            errno = EISDIR;
            save_error("remove", filename);
            return NULL;
        }
        tmp = temporary_name(filename);
        if(!tmp || os_rename(filename, tmp) != 0) {
            save_error("remove", filename);
            return NULL;
        }
    }

    struct dyncfg_file_edit *edit = callocz(1, sizeof(*edit));
    *edit = (struct dyncfg_file_edit){
        .canonical = canonical,
        .name = name,
        .target = strdupz(filename),
        .tmp = tmp,
        .remove = true,
    };
    canonical = name = tmp = NULL;
    return edit;
}

// False when a save did not reach the record, or when a deletion left a copy
// of the record behind. The deletion itself holds: a scan ignores the copy.
bool dyncfg_file_commit(struct dyncfg_file_edit *edit, DYNCFG *df) {
    bool ok = true;
    if(edit->remove) {
        if(edit->tmp)
            ok = remove_temporary(edit->tmp);
        if(inventory.paths && edit->name) {
            if(strcmp(edit->name, edit->canonical))
                dictionary_del(inventory.paths, edit->name);
            dictionary_del(inventory.paths, edit->canonical);
        }
    }
    else {
        if(edit->create) {
            if(!move_to_free_name(edit->tmp, edit->target))
                ok = save_error("create", edit->target);
        }
        else if(os_rename(edit->tmp, edit->target) != 0)
            ok = save_error("rename the new file over", edit->target);

        if(ok) {
            df->dyncfg.saves = edit->saves;
            df->dyncfg.created_ut = edit->created_ut;
            df->dyncfg.modified_ut = edit->modified_ut;
            struct file_owner *owner = edit->claimed ? dictionary_get(inventory.paths, edit->canonical) : NULL;
            if(owner)
                __atomic_store_n(&owner->pending, false, __ATOMIC_RELAXED);
        }
        else {
            remove_temporary(edit->tmp);
            if(edit->claimed)
                dictionary_del(inventory.paths, edit->canonical);
        }
    }
    file_edit_free(edit);
    return ok;
}

static void inventory_block(const char *name) {
    struct file_owner *owner = inventory.paths && name ? dictionary_get(inventory.paths, name) : NULL;
    if(owner)
        __atomic_store_n(&owner->unsafe, true, __ATOMIC_RELAXED);
}

// False when a record that was moved aside could not be put back. What is now
// under its name is not ours, so block changes until the next scan.
bool dyncfg_file_abort(struct dyncfg_file_edit *edit) {
    bool ok = true;
    if(edit->remove) {
        if(edit->tmp && !move_to_free_name(edit->tmp, edit->target)) {
            nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: cannot restore '%s', its content is in '%s'",
                   edit->target, edit->tmp);
            inventory_block(edit->name);
            inventory_block(edit->canonical);
            ok = false;
        }
    }
    else {
        remove_temporary(edit->tmp);
        if(edit->claimed)
            dictionary_del(inventory.paths, edit->canonical);
    }
    file_edit_free(edit);
    return ok;
}

bool dyncfg_file_save(const char *id, DYNCFG *df) {
    struct dyncfg_file_edit *edit = dyncfg_file_prepare_save(id, df);
    return edit && dyncfg_file_commit(edit, df);
}

bool dyncfg_file_read_payload(FILE *fp, BUFFER *payload, size_t expected_size) {
    buffer_flush(payload);
    buffer_need_bytes(payload, expected_size);

    size_t read_size = fread(payload->buffer, 1, expected_size, fp);
    payload->len = read_size;
    payload->buffer[read_size] = '\0';

    return read_size == expected_size && !ferror(fp);
}

// Keep legacy parsing defaults for nonparticipants, but remember when those
// defaults cannot determine a participating job's enabledness or selection.
static bool read_saved(FILE *fp, off_t size, const char *filename, DYNCFG *tmp, char **id, bool *unsafe) {
    char line[PLUGINSD_LINE_MAX];
    HTTP_CONTENT_TYPE content_type = CT_NONE;
    size_t content_length = 0;
    bool seen_disabled = false, seen_source = false;
    bool seen_length = false, seen_content_type = false, read_payload = false;

    while(fgets(line, sizeof(line), fp)) {
        if(strcmp(line, "---\n") == 0) {
            read_payload = true;
            break;
        }

        // A truncated header line or embedded NUL can hide a second key.
        if(!strchr(line, '\n'))
            *unsafe = true;

        char *value = strchr(line, '=');
        if(!value) {
            if(trim(line))
                *unsafe = true;
            continue;
        }

        *value++ = '\0';
        char *key = trim(line);
        if(!key)
            continue;
        value = trim(value);

        if(strcmp(key, "id") == 0) {
            if(*id || !value) {
                *unsafe = true;
                if(*id) {
                    CLEAN_CHAR_P *previous = canonical_name(*id);
                    inventory_claim(previous, "", NULL, true);
                }
            }
            if(value) {
                freez(*id);
                *id = strdupz(value);
            }
        }
        else if(strcmp(key, "user_disabled") == 0) {
            if(seen_disabled || !value || (strcmp(value, "true") && strcmp(value, "false")))
                *unsafe = true;
            seen_disabled = true;
            if(value)
                tmp->dyncfg.user_disabled = !strcmp(value, "true");
        }
        else if(strcmp(key, "source_type") == 0) {
            if(value)
                tmp->dyncfg.source_type = dyncfg_source_type2id(value);
            if(seen_source || !value ||
               (strcmp(value, "none") && strcmp(dyncfg_id2source_type(tmp->dyncfg.source_type), value)))
                *unsafe = true;
            seen_source = true;
        }
        else if(strcmp(key, "content_type") == 0) {
            if(seen_content_type || !value)
                tmp->dyncfg.invalid_payload = true;
            seen_content_type = true;
            if(value)
                content_type = content_type_string2id(value);
        }
        else if(strcmp(key, "content_length") == 0) {
            if(seen_length || !value)
                tmp->dyncfg.invalid_payload = true;
            seen_length = true;
            if(value) {
                char *end;
                errno = 0;
                unsigned long long length = strtoull(value, &end, 10);
                if(!isdigit((unsigned char)*value) || *end || errno || length > DYNCFG_MAX_PAYLOAD_SIZE)
                    tmp->dyncfg.invalid_payload = true;
                content_length = (size_t)length;
            }
        }
        else if(!value)
            continue;
        else if(strcmp(key, "version") == 0) {
            size_t version = strtoull(value, NULL, 10);
            if(version > DYNCFG_VERSION)
                nd_log(NDLS_DAEMON, NDLP_NOTICE,
                       "DYNCFG: configuration file '%s' has version %zu, which is newer than our version %zu",
                       filename, version, DYNCFG_VERSION);
        }
        else if(strcmp(key, "template") == 0) {
            string_freez(tmp->template);
            tmp->template = string_strdupz(value);
        }
        else if(strcmp(key, "host") == 0)
            uuid_parse_flexi(value, tmp->host_uuid.uuid);
        else if(strcmp(key, "path") == 0) {
            string_freez(tmp->path);
            tmp->path = string_strdupz(value);
        }
        else if(strcmp(key, "type") == 0)
            tmp->type = dyncfg_type2id(value);
        else if(strcmp(key, "source") == 0)
            dyncfg_set_dyncfg_source_from_txt(tmp, value);
        else if(strcmp(key, "created") == 0)
            tmp->dyncfg.created_ut = strtoull(value, NULL, 10);
        else if(strcmp(key, "modified") == 0)
            tmp->dyncfg.modified_ut = strtoull(value, NULL, 10);
        else if(strcmp(key, "sync") == 0)
            tmp->sync = !strcmp(value, "true");
        else if(strcmp(key, "saves") == 0)
            tmp->dyncfg.saves = strtoull(value, NULL, 10);
        else if(strcmp(key, "cmds") == 0)
            tmp->cmds = dyncfg_cmds2id(value);
    }

    if(ferror(fp) || !*id)
        return false;

    if(!seen_disabled)
        *unsafe = true;

    // The registration guard covers the parent derived from the exact job ID.
    // Never let a stale template field point a lookup at some other owner.
    if(tmp->template) {
        const char *colon = strrchr(*id, ':');
        if(tmp->type != DYNCFG_TYPE_JOB || !colon || (size_t)(colon - *id) != string_strlen(tmp->template) ||
           strncmp(*id, string2str(tmp->template), colon - *id)) {
            *unsafe = true;
            string_freez(tmp->template);
            tmp->template = NULL; // The node insert callback derives it from the ID.
        }
    }

    bool replacement = tmp->dyncfg.source_type == DYNCFG_SOURCE_TYPE_DYNCFG;
    if(!read_payload) {
        if(replacement || seen_content_type || seen_length)
            tmp->dyncfg.invalid_payload = true;
        return true;
    }

    long position = ftell(fp);
    if(position < 0 || size < position || size - position > DYNCFG_MAX_PAYLOAD_SIZE)
        return false;

    size_t actual = (size_t)(size - position);
    tmp->dyncfg.payload = buffer_create(actual, NULL);
    tmp->dyncfg.payload->content_type = content_type;

    if(!dyncfg_file_read_payload(fp, tmp->dyncfg.payload, actual) || fgetc(fp) != EOF || ferror(fp))
        return false;

    if(!replacement || !seen_content_type || !seen_length || !actual || content_length != actual)
        tmp->dyncfg.invalid_payload = true;

    return true;
}

static void load_saved(const char *name) {
    char filename[PATH_MAX];
    struct stat st;
    DYNCFG tmp = {0};
    CLEAN_CHAR_P *id = NULL;
    bool unsafe = false, loaded = false;

    // Check the file itself for every directory entry, including DT_UNKNOWN
    // and symlinks. Do not block startup on a pipe masquerading as a file.
    if(file_path(filename, sizeof(filename), name) && stat(filename, &st) == 0 && S_ISREG(st.st_mode)) {
        int fd = open(filename, O_RDONLY | O_CLOEXEC | O_NONBLOCK);
        if(fd >= 0) {
            FILE *fp = fdopen(fd, "rb");
            if(fp) {
                if(fstat(fd, &st) == 0 && S_ISREG(st.st_mode))
                    loaded = read_saved(fp, st.st_size, filename, &tmp, &id, &unsafe);
                if(fclose(fp) != 0)
                    unsafe = true;
            }
            else
                close(fd);
        }
    }

    inventory_record(name, id, !loaded || unsafe);
    if(!loaded) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: cannot read saved configuration '%s'", name);
        dyncfg_cleanup(&tmp);
        return;
    }
    if(unsafe || tmp.dyncfg.invalid_payload)
        nd_log(NDLS_DAEMON, NDLP_WARNING, "DYNCFG: invalid saved %s in '%s'",
               unsafe ? "metadata" : "payload", name);

    // the file does not store access masks: start with the defaults, as
    // dyncfg_add_low_level() does; registration swaps in the owner's masks
    tmp.view_access = DYNCFG_DEFAULT_VIEW_ACCESS;
    tmp.edit_access = DYNCFG_DEFAULT_EDIT_ACCESS;

    tmp.dyncfg.status = DYNCFG_STATUS_ORPHAN;
    tmp.dyncfg.restart_required = false;

    dyncfg_set_current_from_dyncfg(&tmp);

    // Heal cmds on load: files written by older binaries can carry a stale
    // mask (e.g. an overridden stock job persisted without REMOVE pre-fix).
    // The invariant elsewhere is cmds := f(type, source_type, cmds); enforce
    // it here too so the conflict_cb SWAP cannot reintroduce a stale mask.
    tmp.cmds = dyncfg_sanitize_cmds(tmp.type, tmp.current.source_type, tmp.cmds);

    if(!dictionary_set(dyncfg_globals.nodes, id, &tmp, sizeof(tmp))) {
        // dyncfg_globals.nodes is being destroyed (dyncfg_shutdown_low_level()):
        // the insert callback never ran, so we still own everything we
        // allocated above - free it exactly as dyncfg_add_internal() does.
        // NULL is unambiguous here only because value_len > 0 and the id is
        // valid - see the set-family contract in dictionary.h
        dyncfg_cleanup(&tmp);
        return;
    }
}

static void log_incomplete_scan(const char *operation, int error) {
    nd_log(NDLS_DAEMON, NDLP_ERR,
           "DYNCFG: cannot %s directory '%s' (%s). Collector jobs waiting for saved settings cannot start. "
           "The Agent cannot save or delete dynamic configurations. Restore directory access and restart the Agent.",
           operation, dyncfg_globals.dir, strerror(error));
}

void dyncfg_load_all(void) {
    inventory.paths = dictionary_create(DICT_OPTION_DONT_OVERWRITE_VALUE);
    dictionary_register_insert_callback(inventory.paths, file_owner_insert, NULL);
    dictionary_register_delete_callback(inventory.paths, file_owner_delete, NULL);

    // Registration starts only after this scan. Until it completes, absence
    // cannot authorize file fallback or a write, even for an unlisted ID.
    inventory.incomplete = true;
    DIR *dir = opendir(dyncfg_globals.dir);
    if(!dir) {
        log_incomplete_scan("open", errno);
        return;
    }

    int read_error = 0;
    for(;;) {
        errno = 0;
        struct dirent *entry = readdir(dir);
        if(!entry) {
            read_error = errno;
            break;
        }
        if(strendswith(entry->d_name, ".dyncfg"))
            load_saved(entry->d_name);
    }

    int close_result = closedir(dir);
    if(read_error)
        log_incomplete_scan("read", read_error);
    else if(close_result != 0)
        log_incomplete_scan("close", errno);
    else
        inventory.incomplete = false;
}

// ----------------------------------------------------------------------------
// schemas loading

static bool dyncfg_read_file_to_buffer(const char *filename, BUFFER *dst) {
    struct stat st = { 0 };
    if(stat(filename, &st) != 0 || !S_ISREG(st.st_mode))
        return false;

    int fd = open(filename, O_RDONLY | O_CLOEXEC | O_NONBLOCK, 0666);
    if(unlikely(fd == -1))
        return false;

    if(fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
        close(fd);
        return false;
    }

    if(unlikely(st.st_size < 0 || (uintmax_t)st.st_size > UINT32_MAX - 2)) {
        close(fd);
        return false;
    }

    size_t file_size = (size_t)st.st_size;

    buffer_flush(dst);
    buffer_need_bytes(dst, file_size + 1); // +1 for the terminating zero

    size_t bytes_read = 0;
    while(bytes_read < file_size) {
        size_t bytes_to_read = file_size - bytes_read;
        if(bytes_to_read > (size_t)SSIZE_MAX)
            bytes_to_read = (size_t)SSIZE_MAX;

        ssize_t r = read(fd, &dst->buffer[bytes_read], bytes_to_read);
        if(likely(r > 0)) {
            bytes_read += (size_t)r;
            continue;
        }

        if(unlikely(r == -1 && errno == EINTR))
            continue;

        buffer_flush(dst);
        close(fd);
        return false;
    }

    dst->len = bytes_read;
    dst->buffer[dst->len] = '\0';

    close(fd);
    return true;
}

static bool dyncfg_get_schema_from(const char *dir, const char *id, BUFFER *dst) {
    char filename[FILENAME_MAX + 1];

    CLEAN_CHAR_P *escaped_id = dyncfg_escape_id_for_filename(id);
    snprintfz(filename, sizeof(filename), "%s/schema.d/%s.json", dir, escaped_id);
    if(dyncfg_read_file_to_buffer(filename, dst))
        return true;

    snprintfz(filename, sizeof(filename), "%s/schema.d/%s.json", dir, id);
    if(dyncfg_read_file_to_buffer(filename, dst))
        return true;

    return false;
}

bool dyncfg_get_schema(const char *id, BUFFER *dst) {
    if(dyncfg_get_schema_from(netdata_configured_user_config_dir, id, dst))
        return true;

    if(dyncfg_get_schema_from(netdata_configured_stock_config_dir, id, dst))
        return true;

    return false;
}
