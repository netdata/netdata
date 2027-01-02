// SPDX-License-Identifier: GPL-3.0-or-later

#include "dictionary-internals.h"

// ----------------------------------------------------------------------------
// unit test

static void dictionary_unittest_free_char_pp(char **pp, size_t entries) {
    for(size_t i = 0; i < entries ;i++)
        freez(pp[i]);

    freez(pp);
}

static char **dictionary_unittest_generate_names(size_t entries) {
    char **names = mallocz(sizeof(char *) * entries);
    for(size_t i = 0; i < entries ;i++) {
        char buf[25 + 1] = "";
        snprintfz(buf, sizeof(buf), "name.%zu.0123456789.%zu!@#$%%^&*(),./[]{}\\|~`", i, entries / 2 + i);
        names[i] = strdupz(buf);
    }
    return names;
}

static char **dictionary_unittest_generate_values(size_t entries) {
    char **values = mallocz(sizeof(char *) * entries);
    for(size_t i = 0; i < entries ;i++) {
        char buf[25 + 1] = "";
        snprintfz(buf, sizeof(buf), "value-%zu-0987654321.%zu%%^&*(),. \t !@#$/[]{}\\|~`", i, entries / 2 + i);
        values[i] = strdupz(buf);
    }
    return values;
}

static size_t dictionary_unittest_set_clone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(values[i]);
        char *val = (char *)dictionary_set(dict, names[i], values[i], vallen);
        if(val == values[i]) { fprintf(stderr, ">>> %s() returns reference to value\n", __FUNCTION__); errors++; }
        if(!val || memcmp(val, values[i], vallen) != 0)  { fprintf(stderr, ">>> %s() returns invalid value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_set_null(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)values;
    size_t errors = 0;
    size_t i = 0;
    for(; i < entries ;i++) {
        void *val = dictionary_set(dict, names[i], NULL, 0);
        if(val != NULL) { fprintf(stderr, ">>> %s() returns a non NULL value\n", __FUNCTION__); errors++; }
    }
    if(dictionary_entries(dict) != i) {
        fprintf(stderr, ">>> %s() dictionary items do not match\n", __FUNCTION__);
        errors++;
    }
    return errors;
}


static size_t dictionary_unittest_set_nonclone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(values[i]);
        char *val = (char *)dictionary_set(dict, names[i], values[i], vallen);
        if(val != values[i]) { fprintf(stderr, ">>> %s() returns invalid pointer to value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_get_clone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(values[i]);
        char *val = (char *)dictionary_get(dict, names[i]);
        if(val == values[i]) { fprintf(stderr, ">>> %s() returns reference to value\n", __FUNCTION__); errors++; }
        if(!val || memcmp(val, values[i], vallen) != 0)  { fprintf(stderr, ">>> %s() returns invalid value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_get_nonclone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        char *val = (char *)dictionary_get(dict, names[i]);
        if(val != values[i]) { fprintf(stderr, ">>> %s() returns invalid pointer to value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_get_nonexisting(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        char *val = (char *)dictionary_get(dict, values[i]);
        if(val) { fprintf(stderr, ">>> %s() returns non-existing item\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_del_nonexisting(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        bool ret = dictionary_del(dict, values[i]);
        if(ret) { fprintf(stderr, ">>> %s() deleted non-existing item\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_del_existing(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)values;
    size_t errors = 0;

    size_t forward_from = 0, forward_to = entries / 3;
    size_t middle_from = forward_to, middle_to = entries * 2 / 3;
    size_t backward_from = middle_to, backward_to = entries;

    for(size_t i = forward_from; i < forward_to ;i++) {
        bool ret = dictionary_del(dict, names[i]);
        if(!ret) { fprintf(stderr, ">>> %s() didn't delete (forward) existing item\n", __FUNCTION__); errors++; }
    }

    for(size_t i = middle_to - 1; i >= middle_from ;i--) {
        bool ret = dictionary_del(dict, names[i]);
        if(!ret) { fprintf(stderr, ">>> %s() didn't delete (middle) existing item\n", __FUNCTION__); errors++; }
    }

    for(size_t i = backward_to - 1; i >= backward_from ;i--) {
        bool ret = dictionary_del(dict, names[i]);
        if(!ret) { fprintf(stderr, ">>> %s() didn't delete (backward) existing item\n", __FUNCTION__); errors++; }
    }

    return errors;
}

static size_t dictionary_unittest_reset_clone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)values;
    // set the name as value too
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(names[i]);
        char *val = (char *)dictionary_set(dict, names[i], names[i], vallen);
        if(val == names[i]) { fprintf(stderr, ">>> %s() returns reference to value\n", __FUNCTION__); errors++; }
        if(!val || memcmp(val, names[i], vallen) != 0)  { fprintf(stderr, ">>> %s() returns invalid value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_reset_nonclone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)values;
    // set the name as value too
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(names[i]);
        char *val = (char *)dictionary_set(dict, names[i], names[i], vallen);
        if(val != names[i]) { fprintf(stderr, ">>> %s() returns invalid pointer to value\n", __FUNCTION__); errors++; }
        if(!val)  { fprintf(stderr, ">>> %s() returns invalid value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static size_t dictionary_unittest_reset_dont_overwrite_nonclone(DICTIONARY *dict, char **names, char **values, size_t entries) {
    // set the name as value too
    size_t errors = 0;
    for(size_t i = 0; i < entries ;i++) {
        size_t vallen = strlen(names[i]);
        char *val = (char *)dictionary_set(dict, names[i], names[i], vallen);
        if(val != values[i]) { fprintf(stderr, ">>> %s() returns invalid pointer to value\n", __FUNCTION__); errors++; }
    }
    return errors;
}

static int dictionary_unittest_walkthrough_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused, void *data __maybe_unused) {
    return 1;
}

static size_t dictionary_unittest_walkthrough(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    int sum = dictionary_walkthrough_read(dict, dictionary_unittest_walkthrough_callback, NULL);
    if(sum < (int)entries) return entries - sum;
    else return sum - entries;
}

static int dictionary_unittest_walkthrough_delete_this_callback(const DICTIONARY_ITEM *item, void *value __maybe_unused, void *data) {
    const char *name = dictionary_acquired_item_name((DICTIONARY_ITEM *)item);

    if(!dictionary_del((DICTIONARY *)data, name))
        return 0;

    return 1;
}

static size_t dictionary_unittest_walkthrough_delete_this(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    int sum = dictionary_walkthrough_write(dict, dictionary_unittest_walkthrough_delete_this_callback, dict);
    if(sum < (int)entries) return entries - sum;
    else return sum - entries;
}

static int dictionary_unittest_walkthrough_stop_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused, void *data __maybe_unused) {
    return -1;
}

static size_t dictionary_unittest_walkthrough_stop(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    (void)entries;
    int sum = dictionary_walkthrough_read(dict, dictionary_unittest_walkthrough_stop_callback, NULL);
    if(sum != -1) return 1;
    return 0;
}

static size_t dictionary_unittest_foreach(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    (void)entries;
    size_t count = 0;
    char *item;
    dfe_start_read(dict, item)
        count++;
    dfe_done(item);

    if(count > entries) return count - entries;
    return entries - count;
}

static size_t dictionary_unittest_foreach_delete_this(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    (void)entries;
    size_t count = 0;
    char *item;
    dfe_start_write(dict, item)
        if(dictionary_del(dict, item_dfe.name)) count++;
    dfe_done(item);

    if(count > entries) return count - entries;
    return entries - count;
}

static size_t dictionary_unittest_reject_unrepresentable_lengths(void) {
    size_t errors = 0;

    DICTIONARY *dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    int value = 1;
    if(dictionary_set_advanced(dict, "key-too-long", (ssize_t)KEY_LEN_MAX + 1, &value, sizeof(value), NULL)) {
        fprintf(stderr, ">>> %s() accepted an unrepresentable key length\n", __FUNCTION__);
        errors++;
    }
    if(dictionary_entries(dict) != 0) {
        fprintf(stderr, ">>> %s() added an item with an unrepresentable key length\n", __FUNCTION__);
        errors++;
    }
    dictionary_destroy(dict);

    DICTIONARY *master = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    DICTIONARY *view = dictionary_create_view(master);
    DICT_ITEM_CONST DICTIONARY_ITEM *master_item = dictionary_set_and_acquire_item(master, "master", &value, sizeof(value));
    if(!master_item) {
        fprintf(stderr, ">>> %s() failed to add the master item\n", __FUNCTION__);
        errors++;
    }
    else {
        if(dictionary_view_set_advanced(view, "view-key-too-long", (ssize_t)KEY_LEN_MAX + 1, master_item)) {
            fprintf(stderr, ">>> %s() accepted an unrepresentable view key length\n", __FUNCTION__);
            errors++;
        }
        if(dictionary_entries(view) != 0) {
            fprintf(stderr, ">>> %s() added a view item with an unrepresentable key length\n", __FUNCTION__);
            errors++;
        }
        dictionary_acquired_item_release(master, master_item);
    }
    dictionary_destroy(view);
    dictionary_destroy(master);

    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    if(dictionary_set(dict, "value-too-large", NULL, (size_t)VALUE_LEN_MAX + 1)) {
        fprintf(stderr, ">>> %s() accepted an unrepresentable value length\n", __FUNCTION__);
        errors++;
    }
    if(dictionary_entries(dict) != 0) {
        fprintf(stderr, ">>> %s() added an item with an unrepresentable value length\n", __FUNCTION__);
        errors++;
    }
    dictionary_destroy(dict);

    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    int original = 1234;
    int *stored = dictionary_set(dict, "existing", &original, sizeof(original));
    if(!stored || *stored != original) {
        fprintf(stderr, ">>> %s() failed to add the baseline item\n", __FUNCTION__);
        errors++;
    }

    if(dictionary_set(dict, "existing", NULL, (size_t)VALUE_LEN_MAX + 1)) {
        fprintf(stderr, ">>> %s() reset an item with an unrepresentable value length\n", __FUNCTION__);
        errors++;
    }

    stored = dictionary_get(dict, "existing");
    if(!stored || *stored != original) {
        fprintf(stderr, ">>> %s() changed the baseline item after rejected reset\n", __FUNCTION__);
        errors++;
    }
    if(dictionary_entries(dict) != 1) {
        fprintf(stderr, ">>> %s() changed dictionary entries after rejected reset\n", __FUNCTION__);
        errors++;
    }
    dictionary_destroy(dict);

    return errors;
}

static size_t dictionary_unittest_destroy(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    (void)entries;
    size_t bytes = dictionary_destroy(dict);
    fprintf(stderr, " %s() freed %zu bytes,", __FUNCTION__, bytes);
    return 0;
}

static usec_t dictionary_unittest_run_and_measure_time(DICTIONARY *dict, char *message, char **names, char **values, size_t entries, size_t *errors, size_t (*callback)(DICTIONARY *dict, char **names, char **values, size_t entries)) {
    fprintf(stderr, "%40s ... ", message);

    usec_t started = now_realtime_usec();
    size_t errs = callback(dict, names, values, entries);
    usec_t ended = now_realtime_usec();
    usec_t dt = ended - started;

    if(callback == dictionary_unittest_destroy) dict = NULL;

    long int found_ok = 0, found_deleted = 0, found_referenced = 0;
    if(dict) {
        DICTIONARY_ITEM *item;
        DOUBLE_LINKED_LIST_FOREACH_FORWARD(dict->items.list, item, prev, next) {
            if(item->refcount >= 0 && !(item ->flags & ITEM_FLAG_DELETED))
                found_ok++;
            else
                found_deleted++;

            if(item->refcount > 0)
                found_referenced++;
        }
    }

    fprintf(stderr, " %zu errors, %d (found %ld) items in dictionary, %d (found %ld) referenced, %d (found %ld) deleted, %"PRIu64" usec \n",
            errs, dict?dict->entries:0, found_ok, dict?dict->referenced_items:0, found_referenced, dict?dict->pending_deletion_items:0, found_deleted, dt);
    *errors += errs;
    return dt;
}

static void dictionary_unittest_clone(DICTIONARY *dict, char **names, char **values, size_t entries, size_t *errors) {
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, errors, dictionary_unittest_set_clone);
    dictionary_unittest_run_and_measure_time(dict, "getting entries", names, values, entries, errors, dictionary_unittest_get_clone);
    dictionary_unittest_run_and_measure_time(dict, "getting non-existing entries", names, values, entries, errors, dictionary_unittest_get_nonexisting);
    dictionary_unittest_run_and_measure_time(dict, "resetting entries", names, values, entries, errors, dictionary_unittest_reset_clone);
    dictionary_unittest_run_and_measure_time(dict, "deleting non-existing entries", names, values, entries, errors, dictionary_unittest_del_nonexisting);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach read loop", names, values, entries, errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback", names, values, entries, errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback stop", names, values, entries, errors, dictionary_unittest_walkthrough_stop);
    dictionary_unittest_run_and_measure_time(dict, "deleting existing entries", names, values, entries, errors, dictionary_unittest_del_existing);
    dictionary_unittest_run_and_measure_time(dict, "walking through empty", names, values, 0, errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach empty", names, values, 0, errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "destroying empty dictionary", names, values, entries, errors, dictionary_unittest_destroy);
}

static void dictionary_unittest_nonclone(DICTIONARY *dict, char **names, char **values, size_t entries, size_t *errors) {
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, errors, dictionary_unittest_set_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "getting entries", names, values, entries, errors, dictionary_unittest_get_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "getting non-existing entries", names, values, entries, errors, dictionary_unittest_get_nonexisting);
    dictionary_unittest_run_and_measure_time(dict, "resetting entries", names, values, entries, errors, dictionary_unittest_reset_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "deleting non-existing entries", names, values, entries, errors, dictionary_unittest_del_nonexisting);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach read loop", names, values, entries, errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback", names, values, entries, errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback stop", names, values, entries, errors, dictionary_unittest_walkthrough_stop);
    dictionary_unittest_run_and_measure_time(dict, "deleting existing entries", names, values, entries, errors, dictionary_unittest_del_existing);
    dictionary_unittest_run_and_measure_time(dict, "walking through empty", names, values, 0, errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach empty", names, values, 0, errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "destroying empty dictionary", names, values, entries, errors, dictionary_unittest_destroy);
}

struct dictionary_unittest_sorting {
    const char *old_name;
    const char *old_value;
    size_t count;
};

static int dictionary_unittest_sorting_callback(const DICTIONARY_ITEM *item, void *value, void *data) {
    const char *name = dictionary_acquired_item_name((DICTIONARY_ITEM *)item);
    struct dictionary_unittest_sorting *t = (struct dictionary_unittest_sorting *)data;
    const char *v = (const char *)value;

    int ret = 0;
    if(t->old_name && strcmp(t->old_name, name) > 0) {
        fprintf(stderr, "name '%s' should be after '%s'\n", t->old_name, name);
        ret = 1;
    }
    t->count++;
    t->old_name = name;
    t->old_value = v;

    return ret;
}

static size_t dictionary_unittest_sorted_walkthrough(DICTIONARY *dict, char **names, char **values, size_t entries) {
    (void)names;
    (void)values;
    struct dictionary_unittest_sorting tmp = { .old_name = NULL, .old_value = NULL, .count = 0 };
    size_t errors;
    errors = dictionary_sorted_walkthrough_read(dict, dictionary_unittest_sorting_callback, &tmp);

    if(tmp.count != entries) {
        fprintf(stderr, "Expected %zu entries, counted %zu\n", entries, tmp.count);
        errors++;
    }
    return errors;
}

static void dictionary_unittest_sorting(DICTIONARY *dict, char **names, char **values, size_t entries, size_t *errors) {
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, errors, dictionary_unittest_set_clone);
    dictionary_unittest_run_and_measure_time(dict, "sorted walkthrough", names, values, entries, errors, dictionary_unittest_sorted_walkthrough);
}

static void dictionary_unittest_null_dfe(DICTIONARY *dict, char **names, char **values, size_t entries, size_t *errors) {
    dictionary_unittest_run_and_measure_time(dict, "adding null value entries", names, values, entries, errors, dictionary_unittest_set_null);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach read loop", names, values, entries, errors, dictionary_unittest_foreach);
}


static int unittest_check_dictionary_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused, void *data __maybe_unused) {
    return 1;
}

static size_t unittest_check_dictionary(const char *label, DICTIONARY *dict, size_t traversable, size_t active_items, size_t deleted_items, size_t referenced_items, size_t pending_deletion) {
    size_t errors = 0;

    size_t ll = 0;
    void *t;
    dfe_start_read(dict, t)
        ll++;
    dfe_done(t);

    fprintf(stderr, "DICT %-20s: dictionary foreach entries %zu, expected %zu...\t\t\t\t\t",
            label, ll, traversable);
    if(ll != traversable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    ll = dictionary_walkthrough_read(dict, unittest_check_dictionary_callback, NULL);
    fprintf(stderr, "DICT %-20s: dictionary walkthrough entries %zu, expected %zu...\t\t\t\t",
            label, ll, traversable);
    if(ll != traversable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    ll = dictionary_sorted_walkthrough_read(dict, unittest_check_dictionary_callback, NULL);
    fprintf(stderr, "DICT %-20s: dictionary sorted walkthrough entries %zu, expected %zu...\t\t\t",
            label, ll, traversable);
    if(ll != traversable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    DICTIONARY_ITEM *item;
    size_t active = 0, deleted = 0, referenced = 0, pending = 0;
    for(item = dict->items.list; item; item = item->next) {
        if(!(item->flags & ITEM_FLAG_DELETED) && !(item->shared->flags & ITEM_FLAG_DELETED))
            active++;
        else {
            deleted++;

            if(item->refcount == 0)
                pending++;
        }

        if(item->refcount > 0)
            referenced++;
    }

    fprintf(stderr, "DICT %-20s: dictionary active items reported %d, counted %zu, expected %zu...\t\t\t",
            label, dict->entries, active, active_items);
    if(active != active_items || active != (size_t)dict->entries) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "DICT %-20s: dictionary deleted items counted %zu, expected %zu...\t\t\t\t",
            label, deleted, deleted_items);
    if(deleted != deleted_items) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "DICT %-20s: dictionary referenced items reported %d, counted %zu, expected %zu...\t\t",
            label, dict->referenced_items, referenced, referenced_items);
    if(referenced != referenced_items || dict->referenced_items != (long int)referenced) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "DICT %-20s: dictionary pending deletion items reported %d, counted %zu, expected %zu...\t",
            label, dict->pending_deletion_items, pending, pending_deletion);
    if(pending != pending_deletion || pending != (size_t)dict->pending_deletion_items) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    return errors;
}

static size_t dictionary_unittest_last_release_before_delete_mark(void) {
    size_t errors = 0;
    const char *name = "pending-delete-race";

    fprintf(stderr, "\nTesting last-release/delete-mark race accounting:\n");

    DICTIONARY *dict = dictionary_create(DICT_OPTION_NONE | DICT_OPTION_NAME_LINK_DONT_CLONE);
    dictionary_set(dict, name, "VALUE", 6);
    DICTIONARY_ITEM *item = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(dict, name);

    errors += unittest_check_dictionary("pre-race", dict, 1, 1, 0, 1, 0);

    dictionary_index_lock_wrlock(dict);
    if(hashtable_delete_unsafe(dict, item_get_name(item), item_get_name_len(item), item) == 0) {
        fprintf(stderr, "failed to remove race item from index\n");
        errors++;
    }
    else
        pointer_del(dict, item);
    dictionary_index_wrlock_unlock(dict);

    dict_item_shared_set_deleted(dict, item);
    item_release(dict, item);
    dict_item_set_deleted(dict, item);

    errors += unittest_check_dictionary("post-race", dict, 0, 0, 1, 0, 1);

    dictionary_garbage_collect(dict);
    errors += unittest_check_dictionary("post-gc", dict, 0, 0, 0, 0, 0);

    dictionary_destroy(dict);

    return errors;
}

static int check_item_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data) {
    return value == data;
}

static size_t unittest_check_item(const char *label, DICTIONARY *dict,
                                  DICTIONARY_ITEM *item, const char *name, const char *value, int refcount,
                                  ITEM_FLAGS deleted_flags, bool searchable, bool browsable, bool linked) {
    size_t errors = 0;

    fprintf(stderr, "ITEM %-20s: name is '%s', expected '%s'...\t\t\t\t\t\t", label, item_get_name(item), name);
    if(strcmp(item_get_name(item), name) != 0) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "ITEM %-20s: value is '%s', expected '%s'...\t\t\t\t\t", label, (const char *)item->shared->value, value);
    if(strcmp((const char *)item->shared->value, value) != 0) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "ITEM %-20s: refcount is %d, expected %d...\t\t\t\t\t\t\t", label, item->refcount, refcount);
    if (item->refcount != refcount) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    fprintf(stderr, "ITEM %-20s: deleted flag is %s, expected %s...\t\t\t\t\t", label,
            (item->flags & ITEM_FLAG_DELETED || item->shared->flags & ITEM_FLAG_DELETED)?"true":"false",
            (deleted_flags & ITEM_FLAG_DELETED)?"true":"false");

    if ((item->flags & ITEM_FLAG_DELETED || item->shared->flags & ITEM_FLAG_DELETED) != (deleted_flags & ITEM_FLAG_DELETED)) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    void *v = dictionary_get(dict, name);
    bool found = v == item->shared->value;
    fprintf(stderr, "ITEM %-20s: searchable %5s, expected %5s...\t\t\t\t\t\t", label,
            found?"true":"false", searchable?"true":"false");
    if(found != searchable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    found = false;
    void *t;
    dfe_start_read(dict, t) {
        if(t == item->shared->value) found = true;
    }
    dfe_done(t);

    fprintf(stderr, "ITEM %-20s: dfe browsable %5s, expected %5s...\t\t\t\t\t", label,
            found?"true":"false", browsable?"true":"false");
    if(found != browsable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    found = dictionary_walkthrough_read(dict, check_item_callback, item->shared->value);
    fprintf(stderr, "ITEM %-20s: walkthrough browsable %5s, expected %5s...\t\t\t\t", label,
            found?"true":"false", browsable?"true":"false");
    if(found != browsable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    found = dictionary_sorted_walkthrough_read(dict, check_item_callback, item->shared->value);
    fprintf(stderr, "ITEM %-20s: sorted walkthrough browsable %5s, expected %5s...\t\t\t", label,
            found?"true":"false", browsable?"true":"false");
    if(found != browsable) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    found = false;
    DICTIONARY_ITEM *n;
    for(n = dict->items.list; n ;n = n->next)
        if(n == item) found = true;

    fprintf(stderr, "ITEM %-20s: linked %5s, expected %5s...\t\t\t\t\t\t", label,
            found?"true":"false", linked?"true":"false");
    if(found != linked) {
        fprintf(stderr, "FAILED\n");
        errors++;
    }
    else
        fprintf(stderr, "OK\n");

    return errors;
}

struct thread_unittest {
    int join;
    DICTIONARY *dict;
    int dups;

    ND_THREAD *thread;
    struct dictionary_stats stats;
};

static void unittest_dict_thread(void *arg) {
    struct thread_unittest *tu = arg;
    // stop is checked last: a thread that starts late still does one round
    do {
        DICT_ITEM_CONST DICTIONARY_ITEM *item =
            dictionary_set_and_acquire_item_advanced(tu->dict, "dict thread checking 1234567890",
                                                     -1, NULL, 0, NULL);
        tu->stats.ops.inserts++;

        dictionary_get(tu->dict, dictionary_acquired_item_name(item));
        tu->stats.ops.searches++;

        void *t1;
        dfe_start_write(tu->dict, t1) {

            // this should delete the referenced item
            dictionary_del(tu->dict, t1_dfe.name);
            tu->stats.ops.deletes++;

            void *t2;
            dfe_start_write(tu->dict, t2) {
                // this should add another
                dictionary_set(tu->dict, t2_dfe.name, NULL, 0);
                tu->stats.ops.inserts++;

                dictionary_get(tu->dict, dictionary_acquired_item_name(item));
                tu->stats.ops.searches++;

                // and this should delete it again
                dictionary_del(tu->dict, t2_dfe.name);
                tu->stats.ops.deletes++;
            }
            dfe_done(t2);
            tu->stats.ops.traversals++;

            // this should fail to add it
            dictionary_set(tu->dict, t1_dfe.name, NULL, 0);
            tu->stats.ops.inserts++;

            dictionary_del(tu->dict, t1_dfe.name);
            tu->stats.ops.deletes++;
        }
        dfe_done(t1);
        tu->stats.ops.traversals++;

        for(int i = 0; i < tu->dups ; i++) {
            dictionary_acquired_item_dup(tu->dict, item);
            dictionary_get(tu->dict, dictionary_acquired_item_name(item));
            tu->stats.ops.searches++;
        }

        for(int i = 0; i < tu->dups ; i++) {
            dictionary_acquired_item_release(tu->dict, item);
            dictionary_del(tu->dict, dictionary_acquired_item_name(item));
            tu->stats.ops.deletes++;
        }

        dictionary_acquired_item_release(tu->dict, item);
        dictionary_del(tu->dict, "dict thread checking 1234567890");
        tu->stats.ops.deletes++;

        // test concurrent deletions and flushes
        {
            if(gettid_cached() % 2) {
                char buf [256 + 1];

                for (int i = 0; i < 1000; i++) {
                    snprintfz(buf, sizeof(buf), "del/flush test %d", i);
                    dictionary_set(tu->dict, buf, NULL, 0);
                    tu->stats.ops.inserts++;
                }

                for (int i = 0; i < 1000; i++) {
                    snprintfz(buf, sizeof(buf), "del/flush test %d", i);
                    dictionary_del(tu->dict, buf);
                    tu->stats.ops.deletes++;
                }
            }
            else {
                for (int i = 0; i < 10; i++) {
                    dictionary_flush(tu->dict);
                    tu->stats.ops.flushes++;
                }
            }
        }
    } while(!__atomic_load_n(&tu->join, __ATOMIC_RELAXED));
}

static int dictionary_unittest_threads(unsigned stress_ms) {
    enum { DICTIONARY_UNITTEST_THREADS = 2 };

    struct thread_unittest tu[DICTIONARY_UNITTEST_THREADS];
    memset(tu, 0, sizeof(struct thread_unittest) * DICTIONARY_UNITTEST_THREADS);

    fprintf(
        stderr,
        "\nChecking dictionary concurrency with %d threads for %u ms...\n",
        DICTIONARY_UNITTEST_THREADS,
        stress_ms);

    // threads testing of dictionary
    struct dictionary_stats stats = {};
    tu[0].join = 0;
    tu[0].dups = 1;
    tu[0].dict = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE, &stats, 0);

    for (int i = 0; i < DICTIONARY_UNITTEST_THREADS; i++) {
        if(i)
            tu[i] = tu[0];

        char buf[100 + 1];
        snprintf(buf, 100, "dict%d", i);
        tu[i].thread = nd_thread_create(buf, NETDATA_THREAD_OPTION_DONT_LOG, unittest_dict_thread, &tu[i]);
    }

    sleep_usec(stress_ms * USEC_PER_MS);

    for (int i = 0; i < DICTIONARY_UNITTEST_THREADS; i++) {
        __atomic_store_n(&tu[i].join, 1, __ATOMIC_RELAXED);

        nd_thread_join(tu[i].thread);

        if(i) {
            tu[0].stats.ops.inserts += tu[i].stats.ops.inserts;
            tu[0].stats.ops.deletes += tu[i].stats.ops.deletes;
            tu[0].stats.ops.searches += tu[i].stats.ops.searches;
            tu[0].stats.ops.flushes += tu[i].stats.ops.flushes;
            tu[0].stats.ops.traversals += tu[i].stats.ops.traversals;
        }
    }

    fprintf(stderr,
            "CALLS : inserts %zu"
            ", deletes %zu"
            ", searches %zu"
            ", traversals %zu"
            ", flushes %zu"
            "\n",
            tu[0].stats.ops.inserts,
            tu[0].stats.ops.deletes,
            tu[0].stats.ops.searches,
            tu[0].stats.ops.traversals,
            tu[0].stats.ops.flushes
    );

#ifdef DICT_WITH_STATS
    fprintf(stderr,
            "ACTUAL: inserts %zu"
            ", deletes %zu"
            ", searches %zu"
            ", traversals %zu"
            ", resets %zu"
            ", flushes %zu"
            ", entries %d"
            ", referenced_items %d"
            ", pending deletions %d"
            ", check spins %zu"
            ", insert spins %zu"
            ", delete spins %zu"
            ", search ignores %zu"
            "\n",
            stats.ops.inserts,
            stats.ops.deletes,
            stats.ops.searches,
            stats.ops.traversals,
            stats.ops.resets,
            stats.ops.flushes,
            tu[0].dict->entries,
            tu[0].dict->referenced_items,
            tu[0].dict->pending_deletion_items,
            stats.spin_locks.use_spins,
            stats.spin_locks.insert_spins,
            stats.spin_locks.delete_spins,
            stats.spin_locks.search_spins
    );
#endif

    // each thread deletes every item it adds and releases every reference it takes
    int errors = 0;
    size_t entries = dictionary_entries(tu[0].dict), referenced = dictionary_referenced_items(tu[0].dict);
    if(!tu[0].stats.ops.traversals || entries || referenced) {
        fprintf(stderr, "ERROR: dictionary concurrency: %zu traversals, %zu entries left, %zu referenced items left\n",
                tu[0].stats.ops.traversals, entries, referenced);
        errors++;
    }

    dictionary_destroy(tu[0].dict);
    return errors;
}

struct thread_view_unittest {
    int join;
    DICTIONARY *master;
    DICTIONARY *view;
    DICTIONARY_ITEM *item_master;
    int dups;
    size_t handoffs;
};

static void unittest_dict_master_thread(void *arg) {
    struct thread_view_unittest *tv = arg;

    DICTIONARY_ITEM *item = NULL;
    int loops = 0;
    while(!__atomic_load_n(&tv->join, __ATOMIC_RELAXED)) {

        if(!item)
            item = dictionary_set_and_acquire_item(tv->master, "ITEM1", "123", strlen("123"));

        if(__atomic_load_n(&tv->item_master, __ATOMIC_RELAXED) != NULL) {
            dictionary_acquired_item_release(tv->master, item);
            dictionary_del(tv->master, "ITEM1");
            item = NULL;
            loops++;
            continue;
        }

        dictionary_acquired_item_dup(tv->master, item); // for the view thread
        __atomic_store_n(&tv->item_master, item, __ATOMIC_RELAXED);
        dictionary_del(tv->master, "ITEM1");


        for(int i = 0; i < tv->dups + loops ; i++) {
            dictionary_acquired_item_dup(tv->master, item);
        }

        for(int i = 0; i < tv->dups + loops ; i++) {
            dictionary_acquired_item_release(tv->master, item);
        }

        dictionary_acquired_item_release(tv->master, item);

        item = NULL;
        loops = 0;
    }
}

static void unittest_dict_view_thread(void *arg) {
    struct thread_view_unittest *tv = arg;

    DICTIONARY_ITEM *m_item = NULL;

    while(!__atomic_load_n(&tv->join, __ATOMIC_RELAXED)) {
        if(!(m_item = __atomic_load_n(&tv->item_master, __ATOMIC_RELAXED)))
            continue;

        DICTIONARY_ITEM *v_item = dictionary_view_set_and_acquire_item(tv->view, "ITEM2", m_item);
        dictionary_acquired_item_release(tv->master, m_item);
        __atomic_store_n(&tv->item_master, NULL, __ATOMIC_RELAXED);

        for(int i = 0; i < tv->dups ; i++) {
            dictionary_acquired_item_dup(tv->view, v_item);
        }

        for(int i = 0; i < tv->dups ; i++) {
            dictionary_acquired_item_release(tv->view, v_item);
        }

        dictionary_del(tv->view, "ITEM2");

        while(!__atomic_load_n(&tv->join, __ATOMIC_RELAXED) && !(m_item = __atomic_load_n(&tv->item_master, __ATOMIC_RELAXED))) {
            dictionary_acquired_item_dup(tv->view, v_item);
            dictionary_acquired_item_release(tv->view, v_item);
        }

        dictionary_acquired_item_release(tv->view, v_item);
        __atomic_add_fetch(&tv->handoffs, 1, __ATOMIC_RELAXED);
    }
}

static struct dictionary_stats stats_master = { 0 };
static struct dictionary_stats stats_view = { 0 };

static int dictionary_unittest_view_threads(unsigned stress_ms) {
    struct thread_view_unittest tv = {
        .join = 0,
        .master = NULL,
        .view = NULL,
        .item_master = NULL,
        .dups = 1,
    };

    // threads testing of dictionary
    tv.master = dictionary_create_advanced(DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_DONT_OVERWRITE_VALUE, &stats_master, 0);
    tv.view = dictionary_create_view(tv.master);
    tv.view->stats = &stats_view;

    fprintf(
        stderr,
        "\nChecking dictionary concurrency with 1 master and 1 view threads for %u ms...\n",
        stress_ms);

    ND_THREAD *master_thread, *view_thread;
    tv.join = 0;

    master_thread = nd_thread_create("master", NETDATA_THREAD_OPTION_DONT_LOG, unittest_dict_master_thread, &tv);

    view_thread = nd_thread_create("view", NETDATA_THREAD_OPTION_DONT_LOG, unittest_dict_view_thread, &tv);

    sleep_usec(stress_ms * USEC_PER_MS);

    // on a busy host the threads may need longer to pass the first item
    for(size_t waited = 0; waited < 1000 && !__atomic_load_n(&tv.handoffs, __ATOMIC_RELAXED); waited++)
        sleep_usec(10 * USEC_PER_MS);

    __atomic_store_n(&tv.join, 1, __ATOMIC_RELAXED);
    nd_thread_join(view_thread);
    nd_thread_join(master_thread);

#ifdef DICT_WITH_STATS
    fprintf(stderr,
            "MASTER: inserts %zu"
            ", deletes %zu"
            ", searches %zu"
            ", resets %zu"
            ", entries %d"
            ", referenced_items %d"
            ", pending deletions %d"
            ", check spins %zu"
            ", insert spins %zu"
            ", delete spins %zu"
            ", search ignores %zu"
            "\n",
            stats_master.ops.inserts,
            stats_master.ops.deletes,
            stats_master.ops.searches,
            stats_master.ops.resets,
            tv.master->entries,
            tv.master->referenced_items,
            tv.master->pending_deletion_items,
            stats_master.spin_locks.use_spins,
            stats_master.spin_locks.insert_spins,
            stats_master.spin_locks.delete_spins,
            stats_master.spin_locks.search_spins
    );
    fprintf(stderr,
            "VIEW  : inserts %zu"
            ", deletes %zu"
            ", searches %zu"
            ", resets %zu"
            ", entries %d"
            ", referenced_items %d"
            ", pending deletions %d"
            ", check spins %zu"
            ", insert spins %zu"
            ", delete spins %zu"
            ", search ignores %zu"
            "\n",
            stats_view.ops.inserts,
            stats_view.ops.deletes,
            stats_view.ops.searches,
            stats_view.ops.resets,
            tv.view->entries,
            tv.view->referenced_items,
            tv.view->pending_deletion_items,
            stats_view.spin_locks.use_spins,
            stats_view.spin_locks.insert_spins,
            stats_view.spin_locks.delete_spins,
            stats_view.spin_locks.search_spins
    );
#endif

    // the master may have stopped just after offering an item that the view did not take
    if(tv.item_master)
        dictionary_acquired_item_release(tv.master, tv.item_master);

    // deleted view items hold their master items until they are garbage collected
    dictionary_garbage_collect(tv.view);
    dictionary_garbage_collect(tv.master);

    int errors = 0;
    size_t master_entries = dictionary_entries(tv.master), master_referenced = dictionary_referenced_items(tv.master);
    size_t view_entries = dictionary_entries(tv.view), view_referenced = dictionary_referenced_items(tv.view);
    if(!tv.handoffs || master_entries || master_referenced || view_entries || view_referenced) {
        fprintf(stderr, "ERROR: dictionary view concurrency: %zu items viewed, left in master: %zu entries, "
                        "%zu referenced, left in view: %zu entries, %zu referenced\n",
                tv.handoffs, master_entries, master_referenced, view_entries, view_referenced);
        errors++;
    }

    dictionary_destroy(tv.master);
    dictionary_destroy(tv.view);

    return errors;
}

// ----------------------------------------------------------------------------
// GC traversal cursor regression test
//
// garbage_collect_pending_deletes() used to free each victim - and therefore run the user's delete
// callback - in the middle of its list walk, while holding an unprotected pointer to the victim's
// successor. A callback that garbage collects the same dictionary could free that successor, and the
// walk then dereferenced freed memory (crash signature: SIGSEGV in garbage_collect_pending_deletes()
// at "item_next = item->next").
//
// The victims are now detached during the walk and delivered after it, so a re-entrant callback walks
// a list they are no longer part of.

struct dict_gc_cursor_test {
    DICTIONARY *dict;
    size_t deletes;                 // how many delete callbacks fired
    size_t reentered;               // how many times we recursed into the GC
    size_t undetached;              // callbacks that ran while a victim was still on the items list
    char order[8];                  // the order the callbacks fired in
    size_t order_len;
};

static void dict_gc_cursor_delete_callback(const DICTIONARY_ITEM *item, void *value __maybe_unused, void *data) {
    struct dict_gc_cursor_test *t = data;

    // The contract this test pins: when a delete callback runs, no victim of this collection is still
    // on the items list. Before the fix the walk freed each victim in turn, so A's callback ran with B
    // still linked, and this counter is what makes that visible without a sanitizer. It matters because
    // the freed-successor read is otherwise unreliable as a signal in a plain build: ARAL usually leaves
    // the slot readable, so the stale refcount still reads REFCOUNT_DELETED and the walk can finish
    // quietly with every other assertion below satisfied. Measured on the unfixed collector, 12
    // plain-build runs: 12 failed - 8 reported this counter, 4 crashed first inside the corrupted
    // traversal. The fixed collector passed 10 of 10 plain and 3 of 3 under ASAN.
    //
    // Look for an uncollected victim specifically - deleted, unreferenced, still linked - not merely a
    // non-empty list: live items legitimately stay on the list throughout delivery, and C below is one.
    // This predicate is right for THIS test, not a general one: the victims here are master items, and
    // a view orphan can carry the deleted flag only on its shared part.
    for(DICTIONARY_ITEM *i = t->dict->items.list; i ; i = i->next) {
        if((i->flags & ITEM_FLAG_DELETED) && i->refcount == 0) {
            t->undetached++;
            break;
        }
    }

    const char *name = dictionary_acquired_item_name((DICTIONARY_ITEM *)item);
    if(name && *name && t->order_len < sizeof(t->order) - 1)
        t->order[t->order_len++] = name[0];

    t->deletes++;

    // Re-enter the garbage collector from inside a delete callback, exactly as a real callback can
    // (the items lock is recursive). Before the fix this freed the walk's cached successor.
    if(name && name[0] == 'A' && !t->reentered) {
        t->reentered++;
        dictionary_garbage_collect(t->dict);
    }
}

static size_t dictionary_gc_cursor_unittest(void) {
    size_t errors = 0;
    struct dictionary_stats stats = {};
    struct dict_gc_cursor_test t = { 0 };

    fprintf(stderr, "\n\nChecking GC traversal cursor (delete callback re-entering the GC)...\n");

    DICTIONARY *dict = dictionary_create_advanced(DICT_OPTION_NONE, &stats, 0);
    t.dict = dict;
    dictionary_register_delete_callback(dict, dict_gc_cursor_delete_callback, &t);

    // two adjacent items, in list order A then B, plus a live item C that is never deleted.
    // C is what keeps the check above honest: it stays linked for the whole collection, so a check that
    // merely asked "is the items list empty?" would report a false victim on the fixed collector.
    DICTIONARY_ITEM *a = dictionary_set_and_acquire_item(dict, "A", "VA", 3);
    DICTIONARY_ITEM *b = dictionary_set_and_acquire_item(dict, "B", "VB", 3);
    dictionary_set(dict, "C", "VC", 3);

    // delete both while referenced: they are only flagged, not freed
    dictionary_del(dict, "A");
    dictionary_del(dict, "B");

    // releasing the references makes both pending-deletion victims
    dictionary_acquired_item_release(dict, a);
    dictionary_acquired_item_release(dict, b);

    // the walk that used to crash here
    dictionary_garbage_collect(dict);

    if(t.deletes != 2) {
        fprintf(stderr, "GC CURSOR: expected exactly 2 delete callbacks, got %zu\n", t.deletes);
        errors++;
    }

    if(t.undetached) {
        fprintf(stderr, "GC CURSOR: %zu delete callback(s) ran while a victim was still linked on the "
                        "items list - the walk is delivering during the traversal, not after it\n",
                t.undetached);
        errors++;
    }

    if(!t.reentered) {
        fprintf(stderr, "GC CURSOR: the delete callback never re-entered the garbage collector - "
                        "the test did not exercise what it is meant to\n");
        errors++;
    }

    t.order[t.order_len] = '\0';
    if(strcmp(t.order, "AB") != 0) {
        fprintf(stderr, "GC CURSOR: expected victims delivered in traversal order 'AB', got '%s'\n", t.order);
        errors++;
    }

    // both victims must be gone and nothing left pending; the live item C must be untouched
    errors += unittest_check_dictionary("gc cursor", dict, 1, 1, 0, 0, 0);

    dictionary_destroy(dict);

    if(!errors)
        fprintf(stderr, "GC traversal cursor test OK\n");

    return errors;
}

// Views discover victims the pending counter never saw: an item deleted on the MASTER orphans the
// view item, and that discovery happens inside item_check_and_acquire_advanced() during the walk.
// So the GC must not stop on a zero pending count when it is collecting a view. Two orphans, so a
// premature exit after the first one is caught.

static size_t dictionary_gc_view_orphans_unittest(void) {
    size_t errors = 0;
    struct dictionary_stats stats = {};

    fprintf(stderr, "\n\nChecking GC on a view collects every master-deleted orphan...\n");

    DICTIONARY *master = dictionary_create_advanced(DICT_OPTION_NONE, &stats, 0);
    DICTIONARY *view = dictionary_create_view(master);

    DICTIONARY_ITEM *m1 = dictionary_set_and_acquire_item(master, "M1", "V1", 3);
    DICTIONARY_ITEM *m2 = dictionary_set_and_acquire_item(master, "M2", "V2", 3);

    DICTIONARY_ITEM *v1 = dictionary_view_set_and_acquire_item(view, "VIEW1", m1);
    DICTIONARY_ITEM *v2 = dictionary_view_set_and_acquire_item(view, "VIEW2", m2);

    dictionary_acquired_item_release(view, v1);
    dictionary_acquired_item_release(view, v2);
    dictionary_acquired_item_release(master, m1);
    dictionary_acquired_item_release(master, m2);

    // delete on the master: both view items are now orphans, but the view's own
    // pending-deletion counter is still zero - nothing marked them
    dictionary_del(master, "M1");
    dictionary_del(master, "M2");

    // the setup is only meaningful if the view really has nothing counted: these orphans are
    // invisible to the pending counter until the walk discovers them
    long int pending_before = DICTIONARY_PENDING_DELETES_GET(view);
    if(pending_before != 0) {
        fprintf(stderr, "GC VIEW ORPHANS: expected 0 pending on the view before the GC, got %ld\n",
                pending_before);
        errors++;
    }

    dictionary_garbage_collect(view);

    // both must be gone; if the walk stopped at a zero pending count, VIEW2 would survive
    errors += unittest_check_dictionary("gc view orphans", view, 0, 0, 0, 0, 0);

    dictionary_destroy(view);
    dictionary_destroy(master);

    if(!errors)
        fprintf(stderr, "GC view orphan collection test OK\n");

    return errors;
}

// A view shares its master's hooks, so when a view item holds the last link of an item, the view's
// garbage collection runs the master's delete callback. For the chart name index that is the whole
// chart teardown. Lookups on the view must not wait for it: the GC used to keep the view's index write
// lock through delivery, so every lookup by name blocked for as long as the callback ran.
//
// The setup follows rrdset_free(): the name is deleted while referenced, the id item is then freed on
// the master (which drops only its own link), and a later view collection runs the callback. Inside it,
// a lookup thread started before the collection looks up a live name on the view, and must finish while
// the callback is still running.

struct dict_gc_view_lookup_test {
    DICTIONARY *view;
    const char *victim_value;
    const char *live_value;
    size_t deletes;
    bool armed;                     // the callback releases the lookup only during the explicit collection
    bool ready;                     // the lookup thread is running
    bool go;                        // released: do the lookup
    bool lookup_done;               // written by the lookup thread
    bool lookup_found_live;         // written by the lookup thread
    bool lookup_done_in_callback;   // the lookup finished while the delete callback was running
};

static void dict_gc_view_lookup_thread(void *arg) {
    struct dict_gc_view_lookup_test *t = arg;

    __atomic_store_n(&t->ready, true, __ATOMIC_RELEASE);
    while(!__atomic_load_n(&t->go, __ATOMIC_ACQUIRE))
        sleep_usec(1000);

    const char *value = dictionary_get(t->view, "NAME-B");
    __atomic_store_n(&t->lookup_found_live, value == t->live_value, __ATOMIC_RELAXED);
    __atomic_store_n(&t->lookup_done, true, __ATOMIC_RELEASE);
}

static void dict_gc_view_lookup_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data) {
    struct dict_gc_view_lookup_test *t = data;

    if(value != t->victim_value)
        return;

    t->deletes++;

    if(!t->armed || __atomic_load_n(&t->go, __ATOMIC_RELAXED))
        return;

    __atomic_store_n(&t->go, true, __ATOMIC_RELEASE);

    usec_t deadline = now_monotonic_usec() + 2 * USEC_PER_SEC;
    while(!__atomic_load_n(&t->lookup_done, __ATOMIC_ACQUIRE) && now_monotonic_usec() < deadline)
        sleep_usec(1000);

    t->lookup_done_in_callback = __atomic_load_n(&t->lookup_done, __ATOMIC_ACQUIRE);
}

static size_t dictionary_gc_view_lookup_unittest(void) {
    size_t errors = 0;
    struct dictionary_stats stats = {};
    struct dict_gc_view_lookup_test t = { 0 };

    fprintf(stderr, "\n\nChecking lookups on a view do not wait for its GC delete callbacks...\n");

    DICTIONARY *master = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE, &stats, 0);
    DICTIONARY *view = dictionary_create_view(master);
    t.view = view;
    dictionary_register_delete_callback(master, dict_gc_view_lookup_delete_callback, &t);

    DICTIONARY_ITEM *ma = dictionary_set_and_acquire_item(master, "ID-A", "VALUE-A", 8);
    DICTIONARY_ITEM *mb = dictionary_set_and_acquire_item(master, "ID-B", "VALUE-B", 8);
    t.victim_value = dictionary_acquired_item_value(ma);
    t.live_value = dictionary_acquired_item_value(mb);

    DICTIONARY_ITEM *va = dictionary_view_set_and_acquire_item(view, "NAME-A", ma);
    DICTIONARY_ITEM *vb = dictionary_view_set_and_acquire_item(view, "NAME-B", mb);
    dictionary_acquired_item_release(view, vb);
    dictionary_acquired_item_release(master, mb);
    dictionary_acquired_item_release(master, ma);

    // rrdset_index_del_name(): delete the name while holding it, so the view item is only flagged
    dictionary_del(view, "NAME-A");
    dictionary_acquired_item_release(view, va);

    // rrdset_index_del(): the id item is unreferenced, so the master frees it at once, dropping only its
    // own link - the view item still holds the value, so no callback yet
    dictionary_del(master, "ID-A");

    if(t.deletes != 0) {
        fprintf(stderr, "GC VIEW LOOKUP: the delete callback ran before the view collection - "
                        "the test did not reach the path it is meant to\n");
        errors++;
    }

    // start the lookup thread outside any dictionary lock, and wait until it runs, so the callback's
    // timer covers only the lookup
    ND_THREAD *thread = nd_thread_create("dictviewlkp", NETDATA_THREAD_OPTION_DONT_LOG, dict_gc_view_lookup_thread, &t);
    if(!thread) {
        fprintf(stderr, "GC VIEW LOOKUP: cannot create the lookup thread\n");
        errors++;
    }
    else {
        while(!__atomic_load_n(&t.ready, __ATOMIC_ACQUIRE))
            sleep_usec(1000);
    }

    // the view collection drops the last link and runs the callback, which releases the lookup
    t.armed = (thread != NULL);
    dictionary_garbage_collect(view);
    t.armed = false;

    if(thread) {
        // a lookup blocked on the view's index lock finishes once the collection releases it; release the
        // thread anyway in case the callback never ran, so the join cannot hang
        __atomic_store_n(&t.go, true, __ATOMIC_RELEASE);
        nd_thread_join(thread);

        if(!t.lookup_done_in_callback) {
            fprintf(stderr, "GC VIEW LOOKUP: a lookup on the view waited for the delete callback to finish - "
                            "the view's index lock is held during delivery\n");
            errors++;
        }

        if(!__atomic_load_n(&t.lookup_found_live, __ATOMIC_RELAXED)) {
            fprintf(stderr, "GC VIEW LOOKUP: the lookup did not return the live item\n");
            errors++;
        }
    }

    if(t.deletes != 1) {
        fprintf(stderr, "GC VIEW LOOKUP: expected exactly 1 delete callback from the view collection, got %zu\n", t.deletes);
        errors++;
    }

    // the live name remains, the victim is gone and nothing is pending
    errors += unittest_check_dictionary("gc view lookup", view, 1, 1, 0, 0, 0);

    dictionary_destroy(view);
    dictionary_destroy(master);

    if(!errors)
        fprintf(stderr, "GC view lookup during delivery test OK\n");

    return errors;
}

// dictionary_write_trylock() never waits for another thread, nests like dictionary_write_lock(), and leaves nothing
// behind when it fails

struct dict_trylock_test {
    DICTIONARY *dict;
    char rw;
    bool locked;
    bool done;      // the thread will not lock the dictionary (again)
    bool release;
};

static int dict_trylock_test_reader_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused, void *data) {
    struct dict_trylock_test *t = data;
    __atomic_store_n(&t->locked, true, __ATOMIC_RELEASE);

    // the limit only bounds a trylock that waits for this thread
    usec_t started = now_monotonic_usec();
    while(!__atomic_load_n(&t->release, __ATOMIC_ACQUIRE) && now_monotonic_usec() - started < 5 * USEC_PER_SEC)
        sleep_usec(1000);
    return -1;
}

static void dict_trylock_test_thread(void *arg) {
    struct dict_trylock_test *t = arg;

    if(t->rw == DICTIONARY_LOCK_READ)
        dictionary_walkthrough_read(t->dict, dict_trylock_test_reader_cb, t);
    else if(dictionary_write_trylock(t->dict)) {
        dict_trylock_test_reader_cb(NULL, NULL, t);
        dictionary_write_unlock(t->dict);
    }

    __atomic_store_n(&t->done, true, __ATOMIC_RELEASE);
}

static size_t dictionary_write_trylock_unittest(void) {
    size_t errors = 0;

    fprintf(stderr, "\n\nChecking dictionary_write_trylock()...\n");

    DICTIONARY *dict = dictionary_create(DICT_OPTION_NONE);
    dictionary_set(dict, "a", "1", 2);

    const char modes[] = { DICTIONARY_LOCK_READ, DICTIONARY_LOCK_WRITE };
    for(size_t i = 0; i < _countof(modes); i++) {
        struct dict_trylock_test t = { .dict = dict, .rw = modes[i] };
        ND_THREAD *thread = nd_thread_create("dicttrylock", NETDATA_THREAD_OPTION_DONT_LOG, dict_trylock_test_thread, &t);
        if(!thread) {
            fprintf(stderr, "WRITE TRYLOCK: cannot create the '%c' thread\n", modes[i]);
            errors++;
            continue;
        }
        while(!__atomic_load_n(&t.locked, __ATOMIC_ACQUIRE) && !__atomic_load_n(&t.done, __ATOMIC_ACQUIRE))
            sleep_usec(1000);

        if(!__atomic_load_n(&t.locked, __ATOMIC_ACQUIRE)) {
            fprintf(stderr, "WRITE TRYLOCK: the '%c' thread did not lock a free dictionary\n", modes[i]);
            nd_thread_join(thread);
            errors++;
            continue;
        }

        for(size_t tries = 0; tries < 100; tries++) {
            if(dictionary_write_trylock(dict)) {
                fprintf(stderr, "WRITE TRYLOCK: succeeded while a '%c' lock is held\n", modes[i]);
                dictionary_write_unlock(dict);
                errors++;
                break;
            }
        }

        __atomic_store_n(&t.release, true, __ATOMIC_RELEASE);
        nd_thread_join(thread);
    }

    // the thread's own read lock is not upgraded
    void *value;
    dfe_start_read(dict, value) {
        if(dictionary_write_trylock(dict)) {
            fprintf(stderr, "WRITE TRYLOCK: succeeded in a thread that has a read lock\n");
            dictionary_write_unlock(dict);
            errors++;
        }
    }
    dfe_done(value);

    // nested, in both orders; every level has to be released before another thread can lock it
    if(!dictionary_write_trylock(dict)) {
        fprintf(stderr, "WRITE TRYLOCK: failed on a free dictionary\n");
        errors++;
    }
    else {
        dictionary_write_lock(dict);
        if(!dictionary_write_trylock(dict)) {
            fprintf(stderr, "WRITE TRYLOCK: failed in the thread that has the lock\n");
            errors++;
        }
        else
            dictionary_write_unlock(dict);
        dictionary_write_unlock(dict);

        dictionary_set(dict, "b", "2", 2);
        dictionary_write_unlock(dict);
    }

    if(dict->items.writer_pid || dict->items.writer_depth || dict->items.rw_spinlock.counter || dictionary_inflight(dict)) {
        fprintf(stderr, "WRITE TRYLOCK: the dictionary is still locked or in use\n");
        errors++;
    }

    errors += unittest_check_dictionary("write trylock", dict, 2, 2, 0, 0, 0);
    dictionary_destroy(dict);

    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    if(!dictionary_write_trylock(dict)) {
        fprintf(stderr, "WRITE TRYLOCK: failed on a single threaded dictionary\n");
        errors++;
    }
    else
        dictionary_write_unlock(dict);
    dictionary_destroy(dict);

    if(!errors)
        fprintf(stderr, "Write trylock test OK\n");

    return errors;
}

size_t dictionary_unittest_views(void) {
    size_t errors = 0;
    struct dictionary_stats stats = {};
    DICTIONARY *master = dictionary_create_advanced(DICT_OPTION_NONE, &stats, 0);
    DICTIONARY *view = dictionary_create_view(master);
    DICTIONARY_ITEM *master_item2 = NULL;
    DICTIONARY_ITEM *view_item2 = NULL;
    DICTIONARY_ITEM *lookup = NULL;

    fprintf(stderr, "\n\nChecking dictionary views...\n");

    // Add an item to both master and view, then remove the view first and the master second
    fprintf(stderr, "\nPASS 1: Adding 1 item to master:\n");
    DICTIONARY_ITEM *item1_on_master = dictionary_set_and_acquire_item(master, "KEY 1", "VALUE1", strlen("VALUE1") + 1);
    errors += unittest_check_dictionary("master", master, 1, 1, 0, 1, 0);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 1: Adding master item to view:\n");
    DICTIONARY_ITEM *item1_on_view = dictionary_view_set_and_acquire_item(view, "KEY 1 ON VIEW", item1_on_master);
    errors += unittest_check_dictionary("view", view, 1, 1, 0, 1, 0);
    errors += unittest_check_item("view", view, item1_on_view, "KEY 1 ON VIEW", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 1: Deleting view item:\n");
    dictionary_del(view, "KEY 1 ON VIEW");
    errors += unittest_check_dictionary("master", master, 1, 1, 0, 1, 0);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 1, 0);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);
    errors += unittest_check_item("view", view, item1_on_view, "KEY 1 ON VIEW", item1_on_master->shared->value, 1, ITEM_FLAG_DELETED, false, false, true);

    fprintf(stderr, "\nPASS 1: Releasing the deleted view item:\n");
    dictionary_acquired_item_release(view, item1_on_view);
    errors += unittest_check_dictionary("master", master, 1, 1, 0, 1, 0);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 0, 1);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 1: Releasing the acquired master item:\n");
    dictionary_acquired_item_release(master, item1_on_master);
    errors += unittest_check_dictionary("master", master, 1, 1, 0, 0, 0);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 0, 1);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 0, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 1: Deleting the released master item:\n");
    dictionary_del(master, "KEY 1");
    errors += unittest_check_dictionary("master", master, 0, 0, 0, 0, 0);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 0, 1);

    // The other way now:
    // Add an item to both master and view, then remove the master first and verify it is deleted on the view also
    fprintf(stderr, "\nPASS 2: Adding 1 item to master:\n");
    item1_on_master = dictionary_set_and_acquire_item(master, "KEY 1", "VALUE1", strlen("VALUE1") + 1);
    errors += unittest_check_dictionary("master", master, 1, 1, 0, 1, 0);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 2: Adding master item to view:\n");
    item1_on_view = dictionary_view_set_and_acquire_item(view, "KEY 1 ON VIEW", item1_on_master);
    errors += unittest_check_dictionary("view", view, 1, 1, 0, 1, 0);
    errors += unittest_check_item("view", view, item1_on_view, "KEY 1 ON VIEW", item1_on_master->shared->value, 1, ITEM_FLAG_NONE, true, true, true);

    fprintf(stderr, "\nPASS 2: Deleting master item:\n");
    dictionary_del(master, "KEY 1");
    garbage_collect_pending_deletes(view);
    errors += unittest_check_dictionary("master", master, 0, 0, 1, 1, 0);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 1, 0);
    errors += unittest_check_item("master", master, item1_on_master, "KEY 1", item1_on_master->shared->value, 1, ITEM_FLAG_DELETED, false, false, true);
    errors += unittest_check_item("view", view, item1_on_view, "KEY 1 ON VIEW", item1_on_master->shared->value, 1, ITEM_FLAG_DELETED, false, false, true);

    fprintf(stderr, "\nPASS 2: Releasing the acquired master item:\n");
    dictionary_acquired_item_release(master, item1_on_master);
    errors += unittest_check_dictionary("master", master, 0, 0, 1, 0, 1);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 1, 0);
    errors += unittest_check_item("view", view, item1_on_view, "KEY 1 ON VIEW", item1_on_master->shared->value, 1, ITEM_FLAG_DELETED, false, false, true);

    fprintf(stderr, "\nPASS 2: Releasing the deleted view item:\n");
    dictionary_acquired_item_release(view, item1_on_view);
    errors += unittest_check_dictionary("master", master, 0, 0, 1, 0, 1);
    errors += unittest_check_dictionary("view", view, 0, 0, 1, 0, 1);

    fprintf(stderr, "\nPASS 3: Replacing a stale view item after master deletion:\n");
    item1_on_master = dictionary_set_and_acquire_item(master, "KEY 1", "VALUE1", strlen("VALUE1") + 1);
    item1_on_view = dictionary_view_set_and_acquire_item(view, "KEY 1 ON VIEW", item1_on_master);
    dictionary_acquired_item_release(view, item1_on_view);
    dictionary_del(master, "KEY 1");

    // Suppress the preflight garbage collection once so view_set() exercises
    // the stale-entry cleanup path inside dict_item_add_or_reset_value_and_acquire().
    __atomic_store_n(&view->last_gc_run_us, now_realtime_usec(), __ATOMIC_RELAXED);

    master_item2 = dictionary_set_and_acquire_item(master, "KEY 1", "VALUE2", strlen("VALUE2") + 1);
    view_item2 = dictionary_view_set_and_acquire_item(view, "KEY 1 ON VIEW", master_item2);

    if(!view_item2) {
        fprintf(stderr, "View replacement returned NULL\n");
        errors++;
    }
    else if(item_flag_check(view_item2, ITEM_FLAG_DELETED) || view_item2->shared != master_item2->shared) {
        fprintf(stderr, "View replacement returned stale/deleted item\n");
        dictionary_acquired_item_release(view, view_item2);
        errors++;
    }
    else
        dictionary_acquired_item_release(view, view_item2);

    lookup = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(view, "KEY 1 ON VIEW");
    if(!lookup || item_flag_check(lookup, ITEM_FLAG_DELETED) || lookup->shared != master_item2->shared) {
        fprintf(stderr, "View lookup did not resolve to the replacement item\n");
        errors++;
    }
    if(lookup)
        dictionary_acquired_item_release(view, lookup);

    dictionary_acquired_item_release(master, master_item2);
    dictionary_acquired_item_release(master, item1_on_master);

    dictionary_destroy(master);
    dictionary_destroy(view);
    return errors;
}

// ----------------------------------------------------------------------------
// Test: dictionary_destroy() TOCTOU race
//
// Stress test for the race where dictionary_destroy() could start force-freeing
// a dictionary while concurrent get/set/traversal operations were still able
// to enter through stale pre-lock destroyed-state checks.
//
// The test runs the racy workload in a forked child process so that a crash
// is detected as a child signal instead of bringing down the test harness.

#ifndef OS_WINDOWS
#include <sys/wait.h>
#endif

#ifndef OS_WINDOWS

struct dict_destroy_race_data {
    DICTIONARY *dict;
    int ready;          // atomic: worker signals it is looping
    int stop;           // atomic: main tells worker to stop
    int refused;        // atomic: inserts the destroy refused (race window hit)
};

// Worker that continuously acquires and releases an item.
// Keep the reference briefly so destroy() can observe an in-flight access in
// the post-index-teardown recheck without forcing the old "already referenced"
// path up front.
static void dict_destroy_race_getter_thread(void *arg) {
    struct dict_destroy_race_data *d = arg;

    __atomic_store_n(&d->ready, 1, __ATOMIC_RELEASE);

    while(!__atomic_load_n(&d->stop, __ATOMIC_RELAXED)) {
        DICTIONARY_ITEM *item = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(d->dict, "key");
        if(item) {
            const char *val = dictionary_acquired_item_value(item);
            if(val) {
                volatile char c __attribute__((unused)) = val[0];
            }
            tinysleep();
            dictionary_acquired_item_release(d->dict, item);
        }
    }
}

// Worker that continuously sets (inserts/updates) items.
static void dict_destroy_race_setter_thread(void *arg) {
    struct dict_destroy_race_data *d = arg;

    __atomic_store_n(&d->ready, 1, __ATOMIC_RELEASE);

    int counter = 0;
    while(!__atomic_load_n(&d->stop, __ATOMIC_RELAXED)) {
        char key[32], val[32];
        // Use unique keys so the test exercises concurrent inserts during
        // destruction without racing on value replacement semantics.
        snprintfz(key, sizeof(key), "key-%d", counter);
        snprintfz(val, sizeof(val), "val-%d", counter);

        // value_len > 0 and the name is valid, so NULL here is unambiguously a
        // refusal by a concurrent destroy (see the set-family contract in
        // dictionary.h). Count it: it is the proof that this test actually
        // reached the destroy-vs-insert window it exists to cover.
        if(!dictionary_set(d->dict, key, val, strlen(val) + 1))
            __atomic_add_fetch(&d->refused, 1, __ATOMIC_RELAXED);

        counter++;
    }
}

// Worker that continuously traverses (dfe_start_read / dfe_done).
static void dict_destroy_race_traverser_thread(void *arg) {
    struct dict_destroy_race_data *d = arg;

    __atomic_store_n(&d->ready, 1, __ATOMIC_RELEASE);

    while(!__atomic_load_n(&d->stop, __ATOMIC_RELAXED)) {
        void *val;
        dfe_start_read(d->dict, val) {
            if(val) {
                volatile char c __attribute__((unused)) = ((const char *)val)[0];
            }
        }
        dfe_done(val);
    }
}

// Anchor thread: enters the dictionary API and stays admitted - holding no
// item reference and none of the dictionary's locks - until told to leave.
//
// This is what makes the rest of the test legal. The documented contract only
// protects a caller that is ALREADY inside the API; a thread holding a
// DICTIONARY * it has not entered with is explicitly unsupported
// (dictionary-internals.h). Without this anchor, a worker below could be
// descheduled between its stop check and its next dictionary call while
// dictionary_destroy() observes inflight == 0 and force-frees the object. The
// worker would then resume into freed memory - a stale-pointer use-after-free
// of the test's own making, which would make this test both flaky and useless
// as proof of the admitted-caller guarantee.
//
// With the anchor admitted, dictionary_destroy() must take one of its deferred
// paths, so the object stays alive until cleanup_destroyed_dictionaries() runs
// after every worker has been joined and the anchor has left.
static void dict_destroy_race_anchor_thread(void *arg) {
    struct dict_destroy_race_data *d = arg;

    dictionary_api_enter(d->dict);
    __atomic_store_n(&d->ready, 1, __ATOMIC_RELEASE);

    while(!__atomic_load_n(&d->stop, __ATOMIC_RELAXED))
        tinysleep();

    dictionary_api_exit(d->dict);
}

// Run the racy workload in a child process: concurrent get/set/traverse
// while the main thread destroys the dictionary. Without the fix this may
// crash or trip internal consistency checks, depending on timing.
static void dict_destroy_race_child(int iterations) {
    // Drain whatever the parent process left queued, then take a baseline.
    // Anything still queued after this is stuck for reasons outside this test
    // and stays stuck, so the count is stable and each iteration below must
    // return to it.
    cleanup_destroyed_dictionaries(false);
    size_t queued_baseline = dictionary_destroy_delayed_count();

    for(int i = 0; i < iterations; i++) {
        DICTIONARY *dict = dictionary_create(DICT_OPTION_NONE);
        dictionary_set(dict, "key", "value", 6);

        struct dict_destroy_race_data getter_data = { .dict = dict, .ready = 0, .stop = 0 };
        struct dict_destroy_race_data setter_data = { .dict = dict, .ready = 0, .stop = 0 };
        struct dict_destroy_race_data traverser_data = { .dict = dict, .ready = 0, .stop = 0 };
        struct dict_destroy_race_data anchor_data = { .dict = dict, .ready = 0, .stop = 0 };

        ND_THREAD *anchor = nd_thread_create(
            "race-anchor", NETDATA_THREAD_OPTION_DONT_LOG,
            dict_destroy_race_anchor_thread, &anchor_data);

        ND_THREAD *getter = nd_thread_create(
            "race-getter", NETDATA_THREAD_OPTION_DONT_LOG,
            dict_destroy_race_getter_thread, &getter_data);

        ND_THREAD *setter = nd_thread_create(
            "race-setter", NETDATA_THREAD_OPTION_DONT_LOG,
            dict_destroy_race_setter_thread, &setter_data);

        ND_THREAD *traverser = nd_thread_create(
            "race-trav", NETDATA_THREAD_OPTION_DONT_LOG,
            dict_destroy_race_traverser_thread, &traverser_data);

        if(!anchor || !getter || !setter || !traverser) {
            // Thread creation failed — stop any that did start and clean up.
            __atomic_store_n(&getter_data.stop, 1, __ATOMIC_RELEASE);
            __atomic_store_n(&setter_data.stop, 1, __ATOMIC_RELEASE);
            __atomic_store_n(&traverser_data.stop, 1, __ATOMIC_RELEASE);
            if(getter) nd_thread_join(getter);
            if(setter) nd_thread_join(setter);
            if(traverser) nd_thread_join(traverser);

            // the anchor leaves last: it is what keeps the object alive
            __atomic_store_n(&anchor_data.stop, 1, __ATOMIC_RELEASE);
            if(anchor) nd_thread_join(anchor);

            dictionary_destroy(dict);
            cleanup_destroyed_dictionaries(false);
            _exit(2);
        }

        // wait for all workers to be running
        // the anchor's ready flag also means "this thread is admitted", which
        // is the precondition that makes the destroy below legal
        while(!__atomic_load_n(&anchor_data.ready, __ATOMIC_ACQUIRE) ||
              !__atomic_load_n(&getter_data.ready, __ATOMIC_ACQUIRE) ||
              !__atomic_load_n(&setter_data.ready, __ATOMIC_ACQUIRE) ||
              !__atomic_load_n(&traverser_data.ready, __ATOMIC_ACQUIRE))
            tinysleep();

        tinysleep();

        // Do not hold a permanent acquired item here: that would force the old
        // "already referenced" delayed-destroy path before destroy() reaches
        // the new destroyed-flag + index-teardown synchronization. Instead,
        // rely on the active workers to create transient in-flight accesses
        // while destroy() races with get/set/traversal.
        size_t freed = dictionary_destroy(dict);

        // This is the admitted-caller guarantee, asserted: the anchor is inside
        // the API, so dictionary_destroy() MUST refuse to free the object and
        // return 0 (having queued it for deferred destruction). A non-zero
        // return means it freed the dictionary out from under an admitted
        // caller, which is the exact bug this test exists to catch.
        if(freed != 0)
            _exit(3);

        // Let the workers actually operate on the now-DESTROYED dictionary.
        // dictionary_destroy() has flagged it (via the deferred-destruction
        // path), so from here every insert must be refused under the index
        // lock. Waiting for the first refusal - rather than setting stop
        // immediately - is what makes each iteration exercise the window this
        // test exists to cover: otherwise the workers can leave their loops
        // before ever calling in again, and the iteration proves nothing.
        // Bounded by wall clock, not by a spin count: the workers loop tightly
        // on a destroyed dictionary, so the first refusal lands in microseconds.
        // The deadline is only ever paid once, because reaching it exits.
        usec_t refuse_deadline = now_monotonic_usec() + 2 * USEC_PER_SEC;
        while(!__atomic_load_n(&setter_data.refused, __ATOMIC_RELAXED) &&
              now_monotonic_usec() < refuse_deadline)
            tinysleep();

        if(!__atomic_load_n(&setter_data.refused, __ATOMIC_RELAXED))
            _exit(5);

        __atomic_store_n(&getter_data.stop, 1, __ATOMIC_RELEASE);
        __atomic_store_n(&setter_data.stop, 1, __ATOMIC_RELEASE);
        __atomic_store_n(&traverser_data.stop, 1, __ATOMIC_RELEASE);
        nd_thread_join(getter);
        nd_thread_join(setter);
        nd_thread_join(traverser);

        // Only now can the object become freeable: every worker has left the
        // API for good, so the anchor can drop the last in-flight count.
        __atomic_store_n(&anchor_data.stop, 1, __ATOMIC_RELEASE);
        nd_thread_join(anchor);

        cleanup_destroyed_dictionaries(false);

        // The deferred destruction MUST have completed: nothing holds an item
        // reference and nothing is inside the API any more, so the dictionary
        // queued above must be gone and the queue back to its baseline.
        //
        // This is what makes the whole test prove something about production
        // bracketing rather than only about the anchor. Every
        // dictionary_api_enter() the workers executed - in the getter, the
        // setter and the traversal - had to be matched by its exit; a single
        // leaked in-flight count, or a leaked item reference, pins the object
        // in the queue forever and fails here.
        //
        // Known limit: removing a bracket PAIR outright keeps the counter
        // balanced, so that reverts to the ASAN-plus-timing detection which
        // originally found the use-after-free. What is caught deterministically
        // here is an unbalanced bracket.
        if(dictionary_destroy_delayed_count() != queued_baseline)
            _exit(4);
    }
}

static int dictionary_destroy_race_unittest(void) {
    const int iterations = nd_is_running_under_ci() ? 10 : 100;

    fprintf(stderr,
            "\nTesting dictionary_destroy() TOCTOU race (%d iterations in child process)...\n",
            iterations);

    fflush(stderr);
    fflush(stdout);

    pid_t pid = fork();
    if(pid == 0) {
        // child — run the racy workload
        dict_destroy_race_child(iterations);
        _exit(0);
    }

    if(pid < 0) {
        fprintf(stderr, "dictionary_destroy() TOCTOU race test: fork() failed: %s\n",
                strerror(errno));
        return 1;
    }

    // Give the child a generous timeout so a hang doesn't stall the suite.
    int timeout_sec = 120;
    int status = 0;
    bool reaped = false;
    for(int elapsed = 0; elapsed < timeout_sec; elapsed++) {
        pid_t rc = waitpid(pid, &status, WNOHANG);
        if(rc > 0) { reaped = true; break; }
        if(rc < 0) {
            if(errno == EINTR)
                continue;
            fprintf(stderr, "dictionary_destroy() TOCTOU race test: waitpid() failed: %s\n",
                    strerror(errno));
            return 1;
        }
        sleep_usec(USEC_PER_SEC);
    }
    if(!reaped) {
        kill(pid, SIGKILL);
        while(waitpid(pid, &status, 0) < 0) {
            if(errno != EINTR) {
                fprintf(stderr, "dictionary_destroy() TOCTOU race test: waitpid() failed after SIGKILL: %s\n",
                        strerror(errno));
                return 1;
            }
        }
        fprintf(stderr, "dictionary_destroy() TOCTOU race test: FAILED — "
                "child hung (killed after %d seconds)\n", timeout_sec);
        return 1;
    }

    if(WIFSIGNALED(status)) {
        int sig = WTERMSIG(status);
        fprintf(stderr,
                "dictionary_destroy() TOCTOU race test: FAILED — "
                "child killed by signal %d (%s) — "
                "dictionary_destroy() still has a TOCTOU in its destroy/access "
                "synchronization path\n",
                sig, strsignal(sig));
        return 1;
    }

    if(WIFEXITED(status) && WEXITSTATUS(status) != 0) {
        int code = WEXITSTATUS(status);

        if(code == 5)
            fprintf(stderr,
                    "dictionary_destroy() TOCTOU race test: FAILED — "
                    "the setter was never refused after the dictionary was destroyed, "
                    "so the race window this test exists to cover was never reached "
                    "(the test, not the engine, needs fixing)\n");
        else if(code == 4)
            fprintf(stderr,
                    "dictionary_destroy() TOCTOU race test: FAILED — "
                    "the deferred destruction never drained: the dictionary is still "
                    "queued after every worker left the API (unbalanced "
                    "dictionary_api_enter()/exit(), or a leaked item reference)\n");
        else if(code == 3)
            fprintf(stderr,
                    "dictionary_destroy() TOCTOU race test: FAILED — "
                    "dictionary_destroy() freed the dictionary while a thread was "
                    "admitted inside the API (in-flight counter ignored)\n");
        else if(code == 2)
            fprintf(stderr,
                    "dictionary_destroy() TOCTOU race test: FAILED — "
                    "child could not create its worker threads\n");
        else
            fprintf(stderr,
                    "dictionary_destroy() TOCTOU race test: FAILED — "
                    "child exited with status %d\n", code);

        return 1;
    }

    fprintf(stderr, "dictionary_destroy() TOCTOU race test: OK\n");
    return 0;
}

// A delayed destruction whose delete callback destroys a nested dictionary that still has a
// referenced item. That nested destroy is queued too, so the cleanup that runs the callback must
// not be holding the queue mutex (backfill releases a chart before its last dimension, so a queued
// chart index can reach this).
static void dict_nested_destroy_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    DICTIONARY **child = value;
    dictionary_destroy(*child);
}

static void dict_nested_destroy_child(void) {
    cleanup_destroyed_dictionaries(false);
    size_t queued_baseline = dictionary_destroy_delayed_count();

    DICTIONARY *child = dictionary_create(DICT_OPTION_NONE);
    const DICTIONARY_ITEM *child_item = dictionary_set_and_acquire_item(child, "dim", "value", 6);

    DICTIONARY *parent = dictionary_create(DICT_OPTION_NONE);
    dictionary_register_delete_callback(parent, dict_nested_destroy_delete_callback, NULL);
    const DICTIONARY_ITEM *parent_item = dictionary_set_and_acquire_item(parent, "chart", &child, sizeof(child));

    // the parent is still referenced: its destruction is queued
    dictionary_destroy(parent);
    dictionary_acquired_item_release(parent, (DICTIONARY_ITEM *)parent_item);

    // frees the parent; its callback queues the still-referenced child, which the shutdown pass
    // must count as still referenced
    size_t remaining = cleanup_destroyed_dictionaries(true);
    if(remaining != queued_baseline + 1 || dictionary_destroy_delayed_count() != queued_baseline + 1)
        _exit(3);

    dictionary_acquired_item_release(child, (DICTIONARY_ITEM *)child_item);
    cleanup_destroyed_dictionaries(false);
    if(dictionary_destroy_delayed_count() != queued_baseline)
        _exit(4);
}

static int dictionary_nested_destroy_unittest(void) {
    fprintf(stderr, "\nTesting a delayed destruction that queues a nested dictionary...\n");

    fflush(stderr);
    fflush(stdout);

    pid_t pid = fork();
    if(pid == 0) {
        dict_nested_destroy_child();
        _exit(0);
    }

    if(pid < 0) {
        fprintf(stderr, "nested delayed destruction test: fork() failed: %s\n", strerror(errno));
        return 1;
    }

    // a self-deadlock never returns: give it a few seconds, then kill it
    int status = 0;
    bool reaped = false;
    for(int elapsed = 0; elapsed < 10 * 10; elapsed++) {
        pid_t rc = waitpid(pid, &status, WNOHANG);
        if(rc > 0) { reaped = true; break; }
        if(rc < 0 && errno != EINTR) {
            fprintf(stderr, "nested delayed destruction test: waitpid() failed: %s\n", strerror(errno));
            return 1;
        }
        sleep_usec(100 * USEC_PER_MS);
    }

    if(!reaped) {
        kill(pid, SIGKILL);
        while(waitpid(pid, &status, 0) < 0 && errno == EINTR) ;
        fprintf(stderr, "nested delayed destruction test: FAILED - deadlocked "
                        "(cleanup held the queue mutex while the delete callback queued a nested dictionary)\n");
        return 1;
    }

    if(!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
        fprintf(stderr, "nested delayed destruction test: FAILED - child status %d "
                        "(3: nested dictionary not queued or not counted, 4: queue did not drain)\n",
                WIFEXITED(status) ? WEXITSTATUS(status) : -1);
        return 1;
    }

    fprintf(stderr, "nested delayed destruction test: OK\n");
    return 0;
}

// A thread whose id is negative in a pid_t (macOS thread ids are 64-bit) must still recognise
// itself as the writer: a nested lock under dictionary_write_lock() must not wait on itself.
static void dict_negative_tid_child(pid_t tid) {
    gettid_cached_set_for_tests(tid);

    DICTIONARY *dict = dictionary_create(DICT_OPTION_NONE);

    dictionary_write_lock(dict);
    dictionary_set(dict, "a", "1", 2);          // nested write lock

    size_t count = 0;
    void *value;
    dfe_start_read(dict, value) {               // nested read lock
        (void)value;
        count++;
    }
    dfe_done(value);

    dictionary_write_unlock(dict);

    if(count != 1)
        _exit(3);

    if(__atomic_load_n(&dict->items.writer_pid, __ATOMIC_RELAXED) != 0)
        _exit(4);

    dictionary_destroy(dict);
}

static int dictionary_negative_tid_unittest(void) {
    const pid_t tids[] = { INT32_MIN, -1 };
    int errors = 0;

    for(size_t i = 0; i < sizeof(tids) / sizeof(tids[0]); i++) {
        fprintf(stderr, "\nTesting nested dictionary locks for thread id %d...\n", (int)tids[i]);

        fflush(stderr);
        fflush(stdout);

        pid_t pid = fork();
        if(pid == 0) {
            dict_negative_tid_child(tids[i]);
            _exit(0);
        }

        if(pid < 0) {
            fprintf(stderr, "negative thread id test: fork() failed: %s\n", strerror(errno));
            return errors + 1;
        }

        // a self-deadlock never returns: give it a few seconds, then kill it
        int status = 0;
        bool reaped = false;
        for(int elapsed = 0; elapsed < 10 * 10; elapsed++) {
            pid_t rc = waitpid(pid, &status, WNOHANG);
            if(rc > 0) { reaped = true; break; }
            if(rc < 0 && errno != EINTR) {
                fprintf(stderr, "negative thread id test: waitpid() failed: %s\n", strerror(errno));
                return errors + 1;
            }
            sleep_usec(100 * USEC_PER_MS);
        }

        // the child may have exited during the last sleep
        if(!reaped) {
            pid_t rc;
            while((rc = waitpid(pid, &status, WNOHANG)) < 0 && errno == EINTR) ;
            if(rc > 0)
                reaped = true;
        }

        if(!reaped) {
            kill(pid, SIGKILL);
            while(waitpid(pid, &status, 0) < 0 && errno == EINTR) ;
            fprintf(stderr, "negative thread id test: FAILED - deadlocked "
                            "(the writer did not recognise itself and waited on its own lock)\n");
            errors++;
            continue;
        }

        if(WIFSIGNALED(status)) {
            fprintf(stderr, "negative thread id test: FAILED - child killed by signal %d (%s)\n",
                    WTERMSIG(status), strsignal(WTERMSIG(status)));
            errors++;
            continue;
        }

        if(!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
            fprintf(stderr, "negative thread id test: FAILED - child status %d "
                            "(3: wrong item count, 4: writer not cleared)\n",
                    WIFEXITED(status) ? WEXITSTATUS(status) : -1);
            errors++;
            continue;
        }

        fprintf(stderr, "negative thread id test: OK\n");
    }

    return errors;
}

#else

static int dictionary_nested_destroy_unittest(void) {
    fprintf(stderr,
            "\nTesting a delayed destruction that queues a nested dictionary: SKIPPED "
            "(fork-based test is unsupported on this platform)\n");
    return 0;
}

static int dictionary_destroy_race_unittest(void) {
    fprintf(stderr,
            "\nTesting dictionary_destroy() TOCTOU race: SKIPPED "
            "(fork-based test is unsupported on this platform)\n");
    return 0;
}

static int dictionary_negative_tid_unittest(void) {
    fprintf(stderr,
            "\nTesting nested dictionary locks for negative thread ids: SKIPPED "
            "(fork-based test is unsupported on this platform)\n");
    return 0;
}

#endif

bool dictionary_traverse_or_destroy_unittest(void) {
    DICTIONARY *dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(dict, "KEY 1", "VALUE1", strlen("VALUE1") + 1);
    dictionary_set(dict, "KEY 2", "VALUE2", strlen("VALUE2") + 1);
    dictionary_set(dict, "KEY 3", "VALUE3", strlen("VALUE3") + 1);

    size_t counted = 0;
    const char *s;
    dfe_start_read(dict, s) {
        if(!counted)
            dictionary_destroy(dict);

        counted++;
    }
    dfe_done(s);

    return counted == 1;
}

/*
 * FIXME: a dictionary-related leak is reported when running the address
 * sanitizer. Need to investigate if it's introduced by the unit-test itself,
 * or the dictionary implementation.
*/
// ============================================================================
// Dictionary benchmark harness for before/after concurrency work (for example
// RCU internals). Keep the workloads stable and the output compact.
// ============================================================================

#define DICT_BENCH_MAX_SAMPLES 4096
#define DICT_BENCH_SAMPLE_EVERY 64

typedef enum {
    DICT_BENCH_READ_NONE = 0,
    DICT_BENCH_READ_TRAVERSAL,
    DICT_BENCH_READ_LOOKUP_HOT,
    DICT_BENCH_READ_LOOKUP_RANDOM,
} dict_bench_read_mode_t;

typedef enum {
    DICT_BENCH_WRITE_NONE = 0,
    DICT_BENCH_WRITE_CHURN,
    DICT_BENCH_WRITE_UPDATE,
} dict_bench_write_mode_t;

struct dict_bench_config {
    const char *workload;
    size_t entries;
    int readers;
    int writers;
    time_t seconds_to_run;
    dict_bench_read_mode_t read_mode;
    dict_bench_write_mode_t write_mode;
};

struct dict_bench_stats {
    uint64_t ops;
    uint64_t items_seen;
    uint64_t latency_total_ut;
    size_t latency_samples_used;
    uint64_t latency_samples_seen;
    usec_t latency_samples[DICT_BENCH_MAX_SAMPLES];
};

struct dict_bench_thread {
    int id;
    int *join;
    DICTIONARY *dict;
    const struct dict_bench_config *cfg;
    struct dict_bench_stats stats;
    bool is_writer;
    uint32_t rng_state;
    ND_THREAD *thread;
};

struct dict_bench_summary {
    uint64_t read_ops;
    uint64_t read_items_seen;
    uint64_t write_ops;
    double read_avg_ut;
    double read_p99_ut;
    double write_avg_ut;
    double write_p99_ut;
};

static int dict_bench_usec_cmp(const void *a, const void *b) {
    const usec_t ua = *(const usec_t *)a;
    const usec_t ub = *(const usec_t *)b;
    return (ua > ub) - (ua < ub);
}

static inline uint32_t dict_bench_rand(uint32_t *state) {
    if(!*state) *state = 1;
    *state ^= *state << 13;
    *state ^= *state >> 17;
    *state ^= *state << 5;
    return *state;
}

static inline void dict_bench_record_latency(struct dict_bench_stats *stats, usec_t latency_ut, uint32_t *rng) {
    stats->latency_total_ut += latency_ut;
    stats->latency_samples_seen++;

    if(stats->latency_samples_used < DICT_BENCH_MAX_SAMPLES)
        stats->latency_samples[stats->latency_samples_used++] = latency_ut;
    else {
        // reservoir sampling: replace a random slot with probability N/total_seen
        uint32_t idx = dict_bench_rand(rng) % stats->latency_samples_seen;
        if(idx < DICT_BENCH_MAX_SAMPLES)
            stats->latency_samples[idx] = latency_ut;
    }
}

static void dict_bench_lookup_key(char *buf, size_t len, size_t key_idx) {
    snprintfz(buf, len, "bench-item-%zu", key_idx);
}

static void dict_bench_reader_thread(void *arg) {
    struct dict_bench_thread *ctx = arg;
    const size_t hot_keys = MIN(ctx->cfg->entries, (size_t)64);

    while(!__atomic_load_n(ctx->join, __ATOMIC_RELAXED)) {
        usec_t started_ut = 0;
        bool sample_latency = ((ctx->stats.ops & (DICT_BENCH_SAMPLE_EVERY - 1)) == 0);

        if(sample_latency)
            started_ut = now_monotonic_usec();

        if(ctx->cfg->read_mode == DICT_BENCH_READ_TRAVERSAL) {
            void *v;
            dfe_start_read(ctx->dict, v) {
                (void)v;
                ctx->stats.items_seen++;
            }
            dfe_done(v);
        }
        else {
            char name[64];
            size_t key_idx;

            if(ctx->cfg->read_mode == DICT_BENCH_READ_LOOKUP_HOT)
                key_idx = dict_bench_rand(&ctx->rng_state) % hot_keys;
            else
                key_idx = dict_bench_rand(&ctx->rng_state) % ctx->cfg->entries;

            dict_bench_lookup_key(name, sizeof(name), key_idx);
            (void)dictionary_get(ctx->dict, name);
        }

        ctx->stats.ops++;

        if(sample_latency)
            dict_bench_record_latency(&ctx->stats, now_monotonic_usec() - started_ut, &ctx->rng_state);
    }
}

static void dict_bench_writer_thread(void *arg) {
    struct dict_bench_thread *ctx = arg;
    uint64_t counter = 0;

    while(!__atomic_load_n(ctx->join, __ATOMIC_RELAXED)) {
        usec_t started_ut = 0;
        bool sample_latency = ((ctx->stats.ops & (DICT_BENCH_SAMPLE_EVERY - 1)) == 0);

        if(sample_latency)
            started_ut = now_monotonic_usec();

        if(ctx->cfg->write_mode == DICT_BENCH_WRITE_CHURN) {
            char buf[64];
            snprintfz(buf, sizeof(buf), "writer-key-%d-%"PRIu64, ctx->id, counter);
            dictionary_set(ctx->dict, buf, NULL, 0);
            dictionary_del(ctx->dict, buf);
        }
        else {
            char buf[64];
            size_t key_idx = dict_bench_rand(&ctx->rng_state) % ctx->cfg->entries;
            uint64_t value = counter;

            dict_bench_lookup_key(buf, sizeof(buf), key_idx);
            dictionary_set(ctx->dict, buf, &value, sizeof(value));
        }

        counter++;
        ctx->stats.ops++;

        if(sample_latency)
            dict_bench_record_latency(&ctx->stats, now_monotonic_usec() - started_ut, &ctx->rng_state);
    }
}

static void dict_bench_prepopulate(DICTIONARY *dict, size_t entries) {
    char name[64];

    for(size_t i = 0; i < entries; i++) {
        uint64_t value = i;
        dict_bench_lookup_key(name, sizeof(name), i);
        dictionary_set(dict, name, &value, sizeof(value));
    }
}

static double dict_bench_percentile_ut(usec_t *samples, size_t samples_used, size_t percentile) {
    if(!samples_used)
        return 0.0;

    qsort(samples, samples_used, sizeof(*samples), dict_bench_usec_cmp);

    size_t idx = ((samples_used - 1) * percentile) / 100;
    return (double)samples[idx];
}

static void dict_bench_aggregate_latency(
    struct dict_bench_thread *threads,
    int count,
    bool writers,
    double *avg_ut,
    double *p99_ut
) {
    size_t max_samples = (size_t)DICT_BENCH_MAX_SAMPLES * count;
    usec_t *samples = callocz(max_samples, sizeof(usec_t));
    size_t samples_used = 0;
    uint64_t total_latency_ut = 0;
    uint64_t total_ops = 0;

    for(int i = 0; i < count; i++) {
        if(threads[i].is_writer != writers)
            continue;

        total_latency_ut += threads[i].stats.latency_total_ut;
        total_ops += threads[i].stats.latency_samples_seen;

        size_t available = max_samples - samples_used;
        size_t copy = MIN(available, threads[i].stats.latency_samples_used);
        if(copy) {
            memcpy(&samples[samples_used], threads[i].stats.latency_samples, copy * sizeof(usec_t));
            samples_used += copy;
        }
    }

    *avg_ut = total_ops ? (double)total_latency_ut / (double)total_ops : 0.0;
    *p99_ut = dict_bench_percentile_ut(samples, samples_used, 99);
    freez(samples);
}

static void dict_bench_run_case(const struct dict_bench_config *cfg) {
    int total_threads = cfg->readers + cfg->writers;
    int join = 0;
    struct dict_bench_thread *threads = callocz(total_threads, sizeof(*threads));
    struct dict_bench_summary summary = {0};
    DICTIONARY *dict = dictionary_create(DICT_OPTION_NONE);
    dict_bench_prepopulate(dict, cfg->entries);

    for(int i = 0; i < cfg->readers; i++) {
        char tname[32];
        threads[i] = (struct dict_bench_thread){
            .id = i,
            .join = &join,
            .dict = dict,
            .cfg = cfg,
            .is_writer = false,
            .rng_state = (uint32_t)(i + 1) * 2654435761U,
        };
        snprintfz(tname, sizeof(tname), "dbread%d", i);
        threads[i].thread = nd_thread_create(tname, NETDATA_THREAD_OPTION_DONT_LOG,
                                             dict_bench_reader_thread, &threads[i]);
    }

    for(int i = 0; i < cfg->writers; i++) {
        int idx = cfg->readers + i;
        char tname[32];
        threads[idx] = (struct dict_bench_thread){
            .id = idx,
            .join = &join,
            .dict = dict,
            .cfg = cfg,
            .is_writer = true,
            .rng_state = (uint32_t)(idx + 1) * 2246822519U,
        };
        snprintfz(tname, sizeof(tname), "dbwrite%d", i);
        threads[idx].thread = nd_thread_create(tname, NETDATA_THREAD_OPTION_DONT_LOG,
                                               dict_bench_writer_thread, &threads[idx]);
    }

    sleep_usec(cfg->seconds_to_run * USEC_PER_SEC);
    __atomic_store_n(&join, 1, __ATOMIC_RELAXED);

    for(int i = 0; i < total_threads; i++) {
        nd_thread_join(threads[i].thread);
        if(threads[i].is_writer)
            summary.write_ops += threads[i].stats.ops;
        else {
            summary.read_ops += threads[i].stats.ops;
            summary.read_items_seen += threads[i].stats.items_seen;
        }
    }

    dict_bench_aggregate_latency(threads, total_threads, false, &summary.read_avg_ut, &summary.read_p99_ut);
    dict_bench_aggregate_latency(threads, total_threads, true, &summary.write_avg_ut, &summary.write_p99_ut);
    dictionary_destroy(dict);
    cleanup_destroyed_dictionaries(false);
    freez(threads);

    if(cfg->read_mode == DICT_BENCH_READ_TRAVERSAL) {
        fprintf(stderr, "%-14s %8zu %8d %8d %14.0f %14.0f %14.0f %14.2f %14.2f %14.2f %14.2f\n",
                cfg->workload,
                cfg->entries,
                cfg->readers,
                cfg->writers,
                cfg->seconds_to_run ? (double)summary.read_ops / cfg->seconds_to_run : 0.0,
                cfg->seconds_to_run ? (double)summary.read_items_seen / cfg->seconds_to_run : 0.0,
                cfg->seconds_to_run ? (double)summary.write_ops / cfg->seconds_to_run : 0.0,
                summary.read_avg_ut,
                summary.read_p99_ut,
                summary.write_avg_ut,
                summary.write_p99_ut);
    }
    else {
        fprintf(stderr, "%-14s %8zu %8d %8d %14.0f %14.0f %14.2f %14.2f %14.2f %14.2f\n",
                cfg->workload,
                cfg->entries,
                cfg->readers,
                cfg->writers,
                cfg->seconds_to_run ? (double)summary.read_ops / cfg->seconds_to_run : 0.0,
                cfg->seconds_to_run ? (double)summary.write_ops / cfg->seconds_to_run : 0.0,
                summary.read_avg_ut,
                summary.read_p99_ut,
                summary.write_avg_ut,
                summary.write_p99_ut);
    }
}

static void dict_bench_print_separator(size_t width) {
    for(size_t i = 0; i < width; i++)
        fputc('-', stderr);
    fputc('\n', stderr);
}

static void dict_bench_print_header_line(const char *line) {
    fprintf(stderr, "%s\n", line);
    dict_bench_print_separator(strlen(line));
}

static void dict_bench_print_suite_header(
    const char *suite,
    const char *read_ops_label,
    const char *read_avg_label,
    const char *read_slow_label,
    const char *writer_desc
) {
    char header[512];

    fprintf(stderr, "\n=== %s ===\n", suite);
    fprintf(stderr, "%s\n", writer_desc);
    snprintfz(header, sizeof(header),
              "%-14s %8s %8s %8s %14s %14s %14s %14s %14s %14s",
              "workload", "entries", "readers", "writers",
              read_ops_label, "write ops/s",
              read_avg_label, read_slow_label, "w avg us", "w slow us");
    dict_bench_print_header_line(header);
}

static void dict_bench_print_traversal_header(void) {
    char header[512];

    fprintf(stderr, "\n=== Dictionary Traversal Benchmark ===\n");
    fprintf(stderr, "Reader workload: full dictionary scan. Writer workload: temporary-key insert followed by delete.\n");
    snprintfz(header, sizeof(header),
              "%-14s %8s %8s %8s %14s %14s %14s %14s %14s %14s %14s",
              "workload", "entries", "readers", "writers",
              "full scans/s", "items visited/s", "write ops/s",
              "avg scan us", "slow scan us", "w avg us", "w slow us");
    dict_bench_print_header_line(header);
}

int dictionary_unittest_benchmark(void) {
    const time_t seconds_to_run = 2;
    const size_t sizes[] = {100, 10000};
    const int readers[] = {1, 4, 8};
    const int writers[] = {0, 1, 2};

    dict_bench_print_traversal_header();
    for(size_t i = 0; i < sizeof(readers) / sizeof(readers[0]); i++) {
        for(size_t j = 0; j < sizeof(writers) / sizeof(writers[0]); j++) {
            struct dict_bench_config cfg = {
                .workload = "traversal",
                .entries = 10000,
                .readers = readers[i],
                .writers = writers[j],
                .seconds_to_run = seconds_to_run,
                .read_mode = DICT_BENCH_READ_TRAVERSAL,
                .write_mode = DICT_BENCH_WRITE_CHURN,
            };
            dict_bench_run_case(&cfg);
        }
    }

    dict_bench_print_suite_header(
        "Dictionary Lookup Benchmark",
        "lookups/s",
        "avg lookup us",
        "slow lookup us",
        "Reader workload: dictionary_get(). Writer workload: overwrite an existing dictionary entry."
    );
    for(size_t s = 0; s < sizeof(sizes) / sizeof(sizes[0]); s++) {
        for(size_t i = 0; i < sizeof(readers) / sizeof(readers[0]); i++) {
            for(size_t j = 0; j < sizeof(writers) / sizeof(writers[0]); j++) {
                struct dict_bench_config hot_cfg = {
                    .workload = "lookup-hot",
                    .entries = sizes[s],
                    .readers = readers[i],
                    .writers = writers[j],
                    .seconds_to_run = seconds_to_run,
                    .read_mode = DICT_BENCH_READ_LOOKUP_HOT,
                    .write_mode = DICT_BENCH_WRITE_UPDATE,
                };
                struct dict_bench_config random_cfg = hot_cfg;
                random_cfg.workload = "lookup-random";
                random_cfg.read_mode = DICT_BENCH_READ_LOOKUP_RANDOM;

                dict_bench_run_case(&hot_cfg);
                dict_bench_run_case(&random_cfg);
            }
        }
    }

    dict_bench_print_suite_header(
        "Dictionary Mixed RW Benchmark",
        "read ops/s",
        "read avg us",
        "slow read us",
        "Reader workload: random lookups. Writer workload depends on the row: update rewrites existing keys, churn inserts then deletes temporary keys."
    );
    {
        const struct dict_bench_config configs[] = {
            {.workload = "mixed-8r1w", .entries = 10000, .readers = 8, .writers = 1, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_UPDATE},
            {.workload = "mixed-8r2w", .entries = 10000, .readers = 8, .writers = 2, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_UPDATE},
            {.workload = "mixed-4r1w", .entries = 10000, .readers = 4, .writers = 1, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_CHURN},
            {.workload = "mixed-4r2w", .entries = 10000, .readers = 4, .writers = 2, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_CHURN},
        };

        for(size_t i = 0; i < sizeof(configs) / sizeof(configs[0]); i++)
            dict_bench_run_case(&configs[i]);
    }

    dict_bench_print_suite_header(
        "Dictionary Writer Cost Benchmark",
        "read ops/s",
        "read avg us",
        "slow read us",
        "Writer workload: 'update' overwrites existing keys, 'churn' inserts then deletes temporary keys; '+r' rows include background readers."
    );
    {
        const struct dict_bench_config configs[] = {
            {.workload = "update-1w", .entries = 10000, .readers = 0, .writers = 1, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_NONE, .write_mode = DICT_BENCH_WRITE_UPDATE},
            {.workload = "update-2w", .entries = 10000, .readers = 0, .writers = 2, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_NONE, .write_mode = DICT_BENCH_WRITE_UPDATE},
            {.workload = "churn-1w",  .entries = 10000, .readers = 0, .writers = 1, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_NONE, .write_mode = DICT_BENCH_WRITE_CHURN},
            {.workload = "churn-2w",  .entries = 10000, .readers = 0, .writers = 2, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_NONE, .write_mode = DICT_BENCH_WRITE_CHURN},
            {.workload = "update+r",  .entries = 10000, .readers = 8, .writers = 1, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_UPDATE},
            {.workload = "churn+r",   .entries = 10000, .readers = 8, .writers = 2, .seconds_to_run = seconds_to_run, .read_mode = DICT_BENCH_READ_LOOKUP_RANDOM, .write_mode = DICT_BENCH_WRITE_CHURN},
        };

        for(size_t i = 0; i < sizeof(configs) / sizeof(configs[0]); i++)
            dict_bench_run_case(&configs[i]);
    }

    fprintf(stderr, "\n");
    return 0;
}

int dictionary_unittest(size_t entries, unsigned stress_ms) {
    if(entries < 10) entries = 10;

    DICTIONARY *dict;
    size_t errors = 0;

    fprintf(stderr, "Generating %zu names and values...\n", entries);
    char **names = dictionary_unittest_generate_names(entries);
    char **values = dictionary_unittest_generate_values(entries);

    fprintf(stderr, "\nCreating dictionary single threaded, clone, %zu items\n", entries);
    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_unittest_clone(dict, names, values, entries, &errors);

    fprintf(stderr, "\nCreating dictionary multi threaded, clone, %zu items\n", entries);
    dict = dictionary_create(DICT_OPTION_NONE);
    dictionary_unittest_clone(dict, names, values, entries, &errors);

    fprintf(stderr, "\nCreating dictionary single threaded, non-clone, add-in-front options, %zu items\n", entries);
    dict = dictionary_create(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_VALUE_LINK_DONT_CLONE |
        DICT_OPTION_ADD_IN_FRONT);
    dictionary_unittest_nonclone(dict, names, values, entries, &errors);

    fprintf(stderr, "\nCreating dictionary multi threaded, non-clone, add-in-front options, %zu items\n", entries);
    dict = dictionary_create(
        DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_VALUE_LINK_DONT_CLONE | DICT_OPTION_ADD_IN_FRONT);
    dictionary_unittest_nonclone(dict, names, values, entries, &errors);

    fprintf(stderr, "\nCreating dictionary single-threaded, non-clone, don't overwrite options, %zu items\n", entries);
    dict = dictionary_create(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_VALUE_LINK_DONT_CLONE |
        DICT_OPTION_DONT_OVERWRITE_VALUE);
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, &errors, dictionary_unittest_set_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "resetting non-overwrite entries", names, values, entries, &errors, dictionary_unittest_reset_dont_overwrite_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach read loop", names, values, entries, &errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback", names, values, entries, &errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback stop", names, values, entries, &errors, dictionary_unittest_walkthrough_stop);
    dictionary_unittest_run_and_measure_time(dict, "destroying full dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    fprintf(stderr, "\nCreating dictionary multi-threaded, non-clone, don't overwrite options, %zu items\n", entries);
    dict = dictionary_create(
        DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_VALUE_LINK_DONT_CLONE | DICT_OPTION_DONT_OVERWRITE_VALUE);
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, &errors, dictionary_unittest_set_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough write delete this", names, values, entries, &errors, dictionary_unittest_walkthrough_delete_this);
    dictionary_unittest_run_and_measure_time(dict, "destroying empty dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    fprintf(stderr, "\nCreating dictionary multi-threaded, non-clone, don't overwrite options, %zu items\n", entries);
    dict = dictionary_create(
        DICT_OPTION_NAME_LINK_DONT_CLONE | DICT_OPTION_VALUE_LINK_DONT_CLONE | DICT_OPTION_DONT_OVERWRITE_VALUE);
    dictionary_unittest_run_and_measure_time(dict, "adding entries", names, values, entries, &errors, dictionary_unittest_set_nonclone);
    dictionary_unittest_run_and_measure_time(dict, "foreach write delete this", names, values, entries, &errors, dictionary_unittest_foreach_delete_this);
    dictionary_unittest_run_and_measure_time(dict, "traverse foreach read loop empty", names, values, 0, &errors, dictionary_unittest_foreach);
    dictionary_unittest_run_and_measure_time(dict, "walkthrough read callback empty", names, values, 0, &errors, dictionary_unittest_walkthrough);
    dictionary_unittest_run_and_measure_time(dict, "destroying empty dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    fprintf(stderr, "\nCreating dictionary single threaded, clone, %zu items\n", entries);
    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_unittest_sorting(dict, names, values, entries, &errors);
    dictionary_unittest_run_and_measure_time(dict, "destroying full dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    fprintf(stderr, "\nCreating dictionary single threaded, clone, %zu items\n", entries);
    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_unittest_null_dfe(dict, names, values, entries, &errors);
    dictionary_unittest_run_and_measure_time(dict, "destroying full dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    fprintf(stderr, "\nCreating dictionary single threaded, noclone, %zu items\n", entries);
    dict = dictionary_create(DICT_OPTION_SINGLE_THREADED | DICT_OPTION_VALUE_LINK_DONT_CLONE);
    dictionary_unittest_null_dfe(dict, names, values, entries, &errors);
    dictionary_unittest_run_and_measure_time(dict, "destroying full dictionary", names, values, entries, &errors, dictionary_unittest_destroy);

    // check reference counters
    {
        fprintf(stderr, "\nTesting reference counters:\n");
        errors += dictionary_unittest_last_release_before_delete_mark();

        dict = dictionary_create(DICT_OPTION_NONE | DICT_OPTION_NAME_LINK_DONT_CLONE);
        errors += unittest_check_dictionary("", dict, 0, 0, 0, 0, 0);

        fprintf(stderr, "\nAdding test item to dictionary and acquiring it\n");
        dictionary_set(dict, "test", "ITEM1", 6);
        DICTIONARY_ITEM *item = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(dict, "test");

        errors += unittest_check_dictionary("", dict, 1, 1, 0, 1, 0);
        errors += unittest_check_item("ACQUIRED", dict, item, "test", "ITEM1", 1, ITEM_FLAG_NONE, true, true, true);

        fprintf(stderr, "\nChecking that reference counters are increased:\n");
        void *t;
        dfe_start_read(dict, t) {
            errors += unittest_check_dictionary("", dict, 1, 1, 0, 1, 0);
            errors += unittest_check_item("ACQUIRED TRAVERSAL", dict, item, "test", "ITEM1", 2, ITEM_FLAG_NONE, true, true, true);
        }
        dfe_done(t);

        fprintf(stderr, "\nChecking that reference counters are decreased:\n");
        errors += unittest_check_dictionary("", dict, 1, 1, 0, 1, 0);
        errors += unittest_check_item("ACQUIRED TRAVERSAL 2", dict, item, "test", "ITEM1", 1, ITEM_FLAG_NONE, true, true, true);

        fprintf(stderr, "\nDeleting the item we have acquired:\n");
        dictionary_del(dict, "test");

        errors += unittest_check_dictionary("", dict, 0, 0, 1, 1, 0);
        errors += unittest_check_item("DELETED", dict, item, "test", "ITEM1", 1, ITEM_FLAG_DELETED, false, false, true);

        fprintf(stderr, "\nAdding another item with the same name of the item we deleted, while being acquired:\n");
        dictionary_set(dict, "test", "ITEM2", 6);
        errors += unittest_check_dictionary("", dict, 1, 1, 1, 1, 0);

        fprintf(stderr, "\nAcquiring the second item:\n");
        DICTIONARY_ITEM *item2 = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(dict, "test");
        errors += unittest_check_item("FIRST", dict, item, "test", "ITEM1", 1, ITEM_FLAG_DELETED, false, false, true);
        errors += unittest_check_item("SECOND", dict, item2, "test", "ITEM2", 1, ITEM_FLAG_NONE, true, true, true);
        errors += unittest_check_dictionary("", dict, 1, 1, 1, 2, 0);

        fprintf(stderr, "\nReleasing the second item (the first is still acquired):\n");
        dictionary_acquired_item_release(dict, (DICTIONARY_ITEM *)item2);
        errors += unittest_check_dictionary("", dict, 1, 1, 1, 1, 0);
        errors += unittest_check_item("FIRST", dict, item, "test", "ITEM1", 1, ITEM_FLAG_DELETED, false, false, true);
        errors += unittest_check_item("SECOND RELEASED", dict, item2, "test", "ITEM2", 0, ITEM_FLAG_NONE, true, true, true);

        fprintf(stderr, "\nDeleting the second item (the first is still acquired):\n");
        dictionary_del(dict, "test");
        errors += unittest_check_dictionary("", dict, 0, 0, 1, 1, 0);
        errors += unittest_check_item("ACQUIRED DELETED", dict, item, "test", "ITEM1", 1, ITEM_FLAG_DELETED, false, false, true);

        fprintf(stderr, "\nReleasing the first item (which we have already deleted):\n");
        dictionary_acquired_item_release(dict, (DICTIONARY_ITEM *)item);
        dfe_start_write(dict, item) ; dfe_done(item);
        errors += unittest_check_dictionary("", dict, 0, 0, 1, 0, 1);

        fprintf(stderr, "\nAdding again the test item to dictionary and acquiring it\n");
        dictionary_set(dict, "test", "ITEM1", 6);
        item = (DICTIONARY_ITEM *)dictionary_get_and_acquire_item(dict, "test");

        errors += unittest_check_dictionary("", dict, 1, 1, 0, 1, 0);
        errors += unittest_check_item("RE-ADDITION", dict, item, "test", "ITEM1", 1, ITEM_FLAG_NONE, true, true, true);

        fprintf(stderr, "\nDestroying the dictionary while we have acquired an item\n");
        dictionary_destroy(dict);

        fprintf(stderr, "Releasing the item (on a destroyed dictionary)\n");
        dictionary_acquired_item_release(dict, (DICTIONARY_ITEM *)item);
        item = NULL;
        dict = NULL;
    }

    dictionary_unittest_free_char_pp(names, entries);
    dictionary_unittest_free_char_pp(values, entries);

    fprintf(stderr, "\nTesting dictionary packed length bounds\n");
    errors += dictionary_unittest_reject_unrepresentable_lengths();

    errors += dictionary_unittest_views();
    errors += dictionary_unittest_threads(stress_ms);
    errors += dictionary_unittest_view_threads(stress_ms);

    if(!dictionary_traverse_or_destroy_unittest()) {
        fprintf(stderr, "Destroy on traversal test failed\n");
        errors++;
    }
    else
        fprintf(stderr, "Destroy on traversal test OK\n");

    errors += dictionary_gc_cursor_unittest();
    errors += dictionary_gc_view_orphans_unittest();
    errors += dictionary_gc_view_lookup_unittest();
    errors += dictionary_write_trylock_unittest();

    errors += dictionary_destroy_race_unittest();
    errors += dictionary_nested_destroy_unittest();
    errors += dictionary_negative_tid_unittest();

    cleanup_destroyed_dictionaries(false);

    size_t delayed = dictionary_destroy_delayed_count();
    if(delayed != 0) {
        fprintf(stderr, "WARNING: There are %zu dictionaries that cannot be destroyed\n", delayed);
    }
    else
        fprintf(stderr, "All dictionaries have been freed: OK\n");

    fprintf(stderr, "\n%zu errors found\n", errors);
    return  errors ? 1 : 0;
}
