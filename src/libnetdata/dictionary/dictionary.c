// SPDX-License-Identifier: GPL-3.0-or-later

#include "dictionary-internals.h"

ARAL *dict_items_aral =  NULL;
ARAL *dict_shared_items_aral = NULL;

struct dictionary_stats dictionary_stats_category_other = {
    .name = "other",
};

// ----------------------------------------------------------------------------
// public locks API

inline void dictionary_write_lock(DICTIONARY *dict) {
    // paired with dictionary_write_unlock(): the caller holds this
    // dictionary's lock in between, so the object must stay alive
    dictionary_api_enter(dict);
    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);
}

inline bool dictionary_write_trylock(DICTIONARY *dict) {
    // when it succeeds, paired with dictionary_write_unlock()
    dictionary_api_enter(dict);
    if(ll_recursive_trylock_write(dict))
        return true;

    dictionary_api_exit(dict);
    return false;
}

inline void dictionary_write_unlock(DICTIONARY *dict) {
    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);
    dictionary_api_exit(dict);
}

// ----------------------------------------------------------------------------
// ARAL for dict and hooks

static ARAL *ar_dict = NULL;
static ARAL *ar_hooks = NULL;

static void dictionary_init_aral(void) {
    if(ar_dict && ar_hooks) return;

    static SPINLOCK spinlock = SPINLOCK_INITIALIZER;
    spinlock_lock(&spinlock);

    if(!ar_dict)
        ar_dict = aral_by_size_acquire(sizeof(DICTIONARY));

    if(!ar_hooks)
        ar_hooks = aral_by_size_acquire(sizeof(struct dictionary_hooks));

    spinlock_unlock(&spinlock);
}

// ----------------------------------------------------------------------------
// callbacks registration

static inline void dictionary_hooks_allocate(DICTIONARY *dict) {
    if(dict->hooks) return;

    dictionary_init_aral();

    dict->hooks = aral_callocz(ar_hooks);
    dict->hooks->links = 1;

    DICTIONARY_STATS_PLUS_MEMORY(dict, 0, sizeof(struct dictionary_hooks), 0);
}

static inline size_t dictionary_hooks_free(DICTIONARY *dict) {
    if(!dict->hooks) return 0;

    REFCOUNT links = __atomic_sub_fetch(&dict->hooks->links, 1, __ATOMIC_ACQUIRE);
    if(links == 0) {
        aral_freez(ar_hooks, dict->hooks);
        dict->hooks = NULL;

        DICTIONARY_STATS_MINUS_MEMORY(dict, 0, sizeof(struct dictionary_hooks), 0);
        return sizeof(struct dictionary_hooks);
    }

    return 0;
}

void dictionary_register_insert_callback(DICTIONARY *dict, dict_cb_insert_t insert_callback, void *data) {
    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: called %s() on a view.", __FUNCTION__ );

    dictionary_hooks_allocate(dict);
    dict->hooks->insert_callback = insert_callback;
    dict->hooks->insert_callback_data = data;
}

void dictionary_register_conflict_callback(DICTIONARY *dict, dict_cb_conflict_t conflict_callback, void *data) {
    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: called %s() on a view.", __FUNCTION__ );

    internal_error(!(dict->options & DICT_OPTION_DONT_OVERWRITE_VALUE), "DICTIONARY: registering conflict callback without DICT_OPTION_DONT_OVERWRITE_VALUE");
    dict->options |= DICT_OPTION_DONT_OVERWRITE_VALUE;

    dictionary_hooks_allocate(dict);
    dict->hooks->conflict_callback = conflict_callback;
    dict->hooks->conflict_callback_data = data;
}

void dictionary_register_react_callback(DICTIONARY *dict, dict_cb_react_t react_callback, void *data) {
    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: called %s() on a view.", __FUNCTION__ );

    dictionary_hooks_allocate(dict);
    dict->hooks->react_callback = react_callback;
    dict->hooks->react_callback_data = data;
}

void dictionary_register_delete_callback(DICTIONARY *dict, dict_cb_delete_t delete_callback,  void *data) {
    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: called %s() on a view.", __FUNCTION__ );

    dictionary_hooks_allocate(dict);
    dict->hooks->delete_callback = delete_callback;
    dict->hooks->delelte_callback_data = data;
}

// ----------------------------------------------------------------------------
// dictionary statistics API

ALWAYS_INLINE
size_t dictionary_version(DICTIONARY *dict) {
    if(unlikely(!dict)) return 0;

    // this is required for views to return the right number
    // garbage_collect_pending_deletes(dict);

    return __atomic_load_n(&dict->version, __ATOMIC_RELAXED);
}

ALWAYS_INLINE
size_t dictionary_entries(DICTIONARY *dict) {
    if(unlikely(!dict)) return 0;

    // this is required for views to return the right number
    // garbage_collect_pending_deletes(dict);

    long int entries = __atomic_load_n(&dict->entries, __ATOMIC_RELAXED);
    internal_fatal(entries < 0, "DICTIONARY: entries is negative: %ld", entries);

    return entries;
}

size_t dictionary_referenced_items(DICTIONARY *dict) {
    if(unlikely(!dict)) return 0;

    long int referenced_items = __atomic_load_n(&dict->referenced_items, __ATOMIC_RELAXED);
    if(referenced_items < 0)
        fatal("DICTIONARY: referenced items is negative: %ld", referenced_items);

    return referenced_items;
}

// items marked deleted and unreferenced, waiting for a garbage collection to free them; on a view,
// items orphaned by a master deletion are counted only once a collection walks past them
size_t dictionary_pending_deletes(DICTIONARY *dict) {
    if(unlikely(!dict)) return 0;

    long int pending = DICTIONARY_PENDING_DELETES_GET(dict);
    if(pending < 0)
        fatal("DICTIONARY: pending deletes is negative: %ld", pending);

    return pending;
}

void dictionary_version_increment(DICTIONARY *dict) {
    __atomic_fetch_add(&dict->version, 1, __ATOMIC_RELAXED);
}

// ----------------------------------------------------------------------------
// tracking allocated dictionaries

#include "dictionary-debug.h"

// ----------------------------------------------------------------------------
// items garbage collector

void garbage_collect_pending_deletes(DICTIONARY *dict) {
    usec_t last_master_deletion_us = dict->hooks?__atomic_load_n(&dict->hooks->last_master_deletion_us, __ATOMIC_RELAXED):0;
    usec_t last_gc_run_us = __atomic_load_n(&dict->last_gc_run_us, __ATOMIC_RELAXED);

    bool is_view = is_view_dictionary(dict);

    if(likely(!(
            DICTIONARY_PENDING_DELETES_GET(dict) > 0 ||
            (is_view && last_master_deletion_us > last_gc_run_us)
            )))
        return;

    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);

    __atomic_store_n(&dict->last_gc_run_us, now_realtime_usec(), __ATOMIC_RELAXED);

    if(is_view)
        dictionary_index_lock_wrlock(dict);

    DICTIONARY_STATS_GARBAGE_COLLECTIONS_PLUS1(dict);

    // The traversal below MUST stay callback-free.
    //
    // item_next is cached without a reference, and that is only safe while nothing can free a
    // linked item under us:
    //
    //  - no other thread can: claiming an item (dict_item_free_or_mark_deleted()) is just a
    //    negative refcount store; the free happens after item_linked_list_remove() acquires the
    //    items write lock we are holding, so a linked-but-claimed successor stays allocated;
    //  - and we must not do it ourselves: dict_item_free_with_hooks() runs the user's delete
    //    callback, which may delete or garbage collect this same dictionary (the items lock is
    //    recursive, so nothing stops it) and free the item item_next points to.
    //
    // So victims are only DETACHED here - unlinked, unindexed (views, inside
    // item_check_and_acquire_advanced()), pending-mark cleared and exclusively owned through the
    // refcount claim - and chained FIFO. Their frees, and therefore every delete callback, run
    // after the traversal is over, where there is no cursor left to invalidate. A callback that
    // re-enters the garbage collector then walks a list these victims are no longer part of, so it
    // can neither see nor free them again.
    //
    // The re-entry is safe on views too: the items lock is recursive, and a view's index write lock - a
    // plain rw_spinlock - is released before delivery (below).
    DICTIONARY_ITEM *detached = NULL, *detached_last = NULL;

    size_t deleted = 0, pending = 0, examined = 0;
    DICTIONARY_ITEM *item = dict->items.list, *item_next;
    while(item) {
        examined++;

        // this will clean up
        item_next = item->next;
        int rc = item_check_and_acquire_advanced(dict, item, is_view);

        if(rc == RC_ITEM_MARKED_FOR_DELETION) {
            // we didn't get a reference

            if(item_is_not_referenced_and_can_be_removed(dict, item)) {
                DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(dict->items.list, item, prev, next);
                long int remaining = item_pending_deletion_clear(dict, item);

                // chain the detached victim, in traversal order;
                // prev/next are dead after the list removal, so ->next is free to reuse
                item->next = NULL;
                if(detached_last)
                    detached_last->next = item;
                else
                    detached = item;
                detached_last = item;

                deleted++;

                // On a master, every victim is a pending-deletion item and they are all counted,
                // so once the counter reaches zero there is nothing left to find: stop, instead of
                // scanning the remaining live items on every insert and delete.
                //
                // On a view we must keep going. A view item orphaned by a MASTER deletion is
                // discovered - and only then counted - by item_check_and_acquire_advanced() above,
                // as this walk reaches it. So a zero counter on a view says nothing about the items
                // the walk has not visited yet, and stopping here would strand them.
                //
                // An item another thread pends after this point is left to the next collection - the
                // entry check at the top of this function tests the counter. Nothing schedules that
                // collection, so on a dictionary that then goes idle the victim waits for the next
                // insert, delete or explicit collect; that is pre-existing behaviour, not a guarantee.
                if(!is_view && !remaining)
                    break;
            }
        }
        else if(rc == RC_ITEM_IS_CURRENTLY_BEING_DELETED)
            ; // do not touch this item (we didn't get a reference)

        else if(rc == RC_ITEM_OK)
            item_release(dict, item);

        item = item_next;
    }

    // A view needs its index write lock only for the walk, which unindexed every victim. Release it
    // before delivery: a view shares its master's hooks, so delivering a victim that held the last link
    // runs the master's delete callback - for the chart name index that is the whole chart teardown -
    // and every lookup on the view would wait for it.
    if(is_view)
        dictionary_index_wrlock_unlock(dict);

    // the traversal is over - deliver the victims, still under the items write lock
    while(detached) {
        DICTIONARY_ITEM *next = detached->next;
        dict_item_free_with_hooks(dict, detached);
        detached = next;
    }

    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);

    // after delivery: the callbacks above may have changed it
    pending = (size_t)DICTIONARY_PENDING_DELETES_GET(dict);

    (void)deleted;
    (void)examined;
    (void)pending;

    dictionary_internal_error(false, dict, "DICTIONARY: garbage collected dictionary, "
                          "examined %zu items, deleted %zu items, still pending %zu items",
                          examined, deleted, pending);
}

void dictionary_garbage_collect(DICTIONARY *dict) {
    if(!dict) return;

    dictionary_api_enter(dict);
    garbage_collect_pending_deletes(dict);
    dictionary_api_exit(dict);
}

// Like dictionary_garbage_collect(), but the victims' delete callbacks run
// OUTSIDE the dictionary locks: under the items write lock the
// pending-deletion victims (already hashtable-unlinked) are DETACHED - removed
// from the items list with their pending marks cleared - and their delete
// callbacks are delivered only after the lock is released.
//
// Use this instead of dictionary_garbage_collect() whenever the delete
// callback can deliver results to waiters (take mutexes, invoke arbitrary
// code): the stock garbage collector fires delete callbacks under the items
// WRITE lock, which deadlocks against any waiter that touches the dictionary
// while holding the resources the callback needs.
//
// Returns the number of victims delivered. Not supported on views.
size_t dictionary_garbage_collect_and_deliver(DICTIONARY *dict) {
    if(!dict) return 0;

    dictionary_api_enter(dict);

    // hard API misuse, same class (and same handling) as the view check in
    // dictionary_set_and_acquire_item_advanced(): a view here would scan
    // master items with is_view=false and skip the index wrlock the view GC
    // path requires - silent corruption in release builds if merely internal
    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: dictionary_garbage_collect_and_deliver() does not support views.");

    // the happy path pays nothing
    if(DICTIONARY_PENDING_DELETES_GET(dict) <= 0) {
        dictionary_api_exit(dict);
        return 0;
    }

    DICTIONARY_ITEM *detached = NULL;

    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);

    __atomic_store_n(&dict->last_gc_run_us, now_realtime_usec(), __ATOMIC_RELAXED);
    DICTIONARY_STATS_GARBAGE_COLLECTIONS_PLUS1(dict);

    size_t pending = 0;
    DICTIONARY_ITEM *item = dict->items.list, *item_next;
    while(item) {
        item_next = item->next;
        int rc = item_check_and_acquire_advanced(dict, item, false);

        if(rc == RC_ITEM_MARKED_FOR_DELETION) {
            // we didn't get a reference

            if(item_is_not_referenced_and_can_be_removed(dict, item)) {
                DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(dict->items.list, item, prev, next);
                pending = item_pending_deletion_clear(dict, item);

                // chain the detached victim; prev/next are dead after the
                // list removal, so ->next is free to reuse
                item->next = detached;
                detached = item;

                if(!pending)
                    break;
            }
        }
        else if(rc == RC_ITEM_IS_CURRENTLY_BEING_DELETED)
            ; // do not touch this item (we didn't get a reference)

        else if(rc == RC_ITEM_OK)
            item_release(dict, item);

        item = item_next;
    }

    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);

    // deliver outside all dictionary locks
    size_t delivered = 0;
    while(detached) {
        DICTIONARY_ITEM *next = detached->next;
        dict_item_free_with_hooks(dict, detached); // runs the delete callback lock-free
        detached = next;
        delivered++;
    }

    dictionary_api_exit(dict);

    return delivered;
}

// ----------------------------------------------------------------------------

void dictionary_static_items_aral_init(void) {
    static SPINLOCK spinlock;

    if(unlikely(!dict_items_aral || !dict_shared_items_aral)) {
        spinlock_lock(&spinlock);

        if(!dict_items_aral)
            dict_items_aral = aral_by_size_acquire(sizeof(DICTIONARY_ITEM));

        if(!dict_shared_items_aral)
            dict_shared_items_aral = aral_by_size_acquire(sizeof(DICTIONARY_ITEM_SHARED));

        spinlock_unlock(&spinlock);
    }
}

// ----------------------------------------------------------------------------
// delayed destruction of dictionaries

static bool dictionary_free_all_resources(DICTIONARY *dict, size_t *mem, bool force) {
    if(mem)
        *mem = 0;

    // referenced_items keeps items alive; inflight keeps this object alive
    if(!force && (dictionary_referenced_items(dict) || dictionary_inflight(dict)))
        return false;

    size_t dict_size = 0, counted_items = 0, item_size = 0, index_size = 0;
    (void)counted_items;

#ifdef NETDATA_INTERNAL_CHECKS
    long int entries = dict->entries;
    long int referenced_items = dict->referenced_items;
    long int pending_deletion_items = dict->pending_deletion_items;
#endif

    // destroy the index
    dictionary_index_lock_wrlock(dict);
    index_size += hashtable_destroy_unsafe(dict);
    dictionary_index_wrlock_unlock(dict);

    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);
    DICTIONARY_ITEM *item = dict->items.list;
    while (item) {
        // cache item->next
        // because we are going to free item
        DICTIONARY_ITEM *item_next = item->next;

        item_size += dict_item_free_with_hooks(dict, item);
        item = item_next;

        // to speed up destruction, we don't unlink the item
        // from the linked-list here

        counted_items++;
    }
    dict->items.list = NULL;
    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);

    dict_size += dictionary_locks_destroy(dict);
    dict_size += reference_counter_free(dict);
    dict_size += dictionary_hooks_free(dict);
    dict_size += sizeof(DICTIONARY);
    DICTIONARY_STATS_MINUS_MEMORY(dict, 0, sizeof(DICTIONARY), 0);

    if(dict->value_aral)
        aral_by_size_release(dict->value_aral);

    dictionary_debug_untrack_dict(dict);
    aral_freez(ar_dict, dict);

    internal_error(
        false,
        "DICTIONARY: Freed dictionary having %ld (counted %zu) entries, %ld referenced, %ld pending deletion, total freed memory: %zu bytes (sizeof(dict) = %zu, sizeof(item) = %zu).",
        entries, counted_items, referenced_items, pending_deletion_items,
        dict_size + item_size, sizeof(DICTIONARY), sizeof(DICTIONARY_ITEM) + sizeof(DICTIONARY_ITEM_SHARED));

    if(mem)
        *mem = dict_size + item_size + index_size;

    return true;
}

// guards the queue list only; never held while a dictionary is freed
netdata_mutex_t dictionaries_waiting_to_be_destroyed_mutex;
static DICTIONARY *dictionaries_waiting_to_be_destroyed = NULL;

// held for a whole cleanup pass, so that passes do not overlap
static netdata_mutex_t dictionaries_cleanup_mutex;

static void __attribute__((constructor)) init_mutex(void) {
    netdata_mutex_init(&dictionaries_waiting_to_be_destroyed_mutex);
    netdata_mutex_init(&dictionaries_cleanup_mutex);
}

static void __attribute__((destructor)) destroy_mutex(void) {
    netdata_mutex_destroy(&dictionaries_waiting_to_be_destroyed_mutex);
    netdata_mutex_destroy(&dictionaries_cleanup_mutex);
}

#ifdef FSANITIZE_ADDRESS
DEFINE_JUDYL_TYPED(STACKTRACE, size_t);
#endif

static void dictionary_queue_for_destruction(DICTIONARY *dict) {
    netdata_mutex_lock(&dictionaries_waiting_to_be_destroyed_mutex);

    if(dict_flag_check(dict, DICT_FLAG_QUEUED_FOR_DESTRUCTION))
        goto cleanup;

    DICTIONARY_STATS_DICT_DESTROY_QUEUED_PLUS1(dict);
    dict_flag_set(dict, DICT_FLAG_DESTROYED);
    dict_flag_set(dict, DICT_FLAG_QUEUED_FOR_DESTRUCTION);

    dict->next = dictionaries_waiting_to_be_destroyed;
    dictionaries_waiting_to_be_destroyed = dict;

cleanup:
    netdata_mutex_unlock(&dictionaries_waiting_to_be_destroyed_mutex);
}

size_t dictionary_destroy_delayed_count(void) {
    netdata_mutex_lock(&dictionaries_waiting_to_be_destroyed_mutex);

    size_t count = 0;
    for(DICTIONARY *dict = dictionaries_waiting_to_be_destroyed, *next; dict ; dict = next) {
        next = dict->next;
        count++;
    }

    netdata_mutex_unlock(&dictionaries_waiting_to_be_destroyed_mutex);
    return count;
}

static size_t cleanup_destroyed_dictionaries_pass(bool shutdown __maybe_unused, size_t *freed)
{
    *freed = 0;

    // Take the whole queue and free it without holding the queue mutex: freeing a dictionary runs its delete
    // callbacks, and a callback that destroys a nested dictionary that still has referenced items queues it,
    // which takes the queue mutex again.
    netdata_mutex_lock(&dictionaries_waiting_to_be_destroyed_mutex);
    DICTIONARY *queued = dictionaries_waiting_to_be_destroyed;
    dictionaries_waiting_to_be_destroyed = NULL;
    netdata_mutex_unlock(&dictionaries_waiting_to_be_destroyed_mutex);

    if (!queued)
        return 0;

    size_t remaining = 0;

#ifdef FSANITIZE_ADDRESS
    // Create Judy arrays for tracking stats by stacktrace
    STACKTRACE_JudyLSet dict_counts = { 0 };     // Count of dictionaries per stacktrace
    STACKTRACE_JudyLSet item_counts = { 0 };     // Count of items per stacktrace
    STACKTRACE_JudyLSet item_stacktrace_counts = { 0 }; // Count of items by their creation stacktrace
    
    STACKTRACE_INIT(&dict_counts);
    STACKTRACE_INIT(&item_counts);
    STACKTRACE_INIT(&item_stacktrace_counts);
#endif

    DICTIONARY *dict, *next = NULL, *survivors = NULL, *survivors_last = NULL;
    for(dict = queued; dict ; dict = next) {
        next = dict->next;

        DICTIONARY_STATS_DICT_DESTROY_QUEUED_MINUS1(dict);
        if(dictionary_free_all_resources(dict, NULL, false))
            (*freed)++;
        else {
#ifdef FSANITIZE_ADDRESS
            size_t ref_items = dictionary_referenced_items(dict);

            // Track this dictionary for deduplication reporting
            if (shutdown) {
                // Process all stacktraces from this dictionary
                for (int i = 0; i < dict->stacktraces.num_stacktraces; i++) {
                    if (dict->stacktraces.stacktraces[i]) {
                        // Update dictionary count
                        uintptr_t key = (uintptr_t)dict->stacktraces.stacktraces[i];
                        size_t dict_count = STACKTRACE_GET(&dict_counts, key);
                        dict_count++;
                        STACKTRACE_SET(&dict_counts, key, dict_count);

                        // Update item count
                        size_t items_count = STACKTRACE_GET(&item_counts, key);
                        items_count += ref_items;
                        STACKTRACE_SET(&item_counts, key, items_count);
                    }
                }
            }
#endif

            DICTIONARY_STATS_DICT_DESTROY_QUEUED_PLUS1(dict);
            dict->next = NULL;
            if(survivors_last) survivors_last->next = dict;
            else survivors = dict;
            survivors_last = dict;
            remaining++;
        }
    }

#ifdef FSANITIZE_ADDRESS
    if (remaining > 0 && shutdown && !*freed) {
        // Print deduplicated report
        fprintf(stderr, "WARNING: There are %zu dictionaries with references in them, that cannot be destroyed.\n", 
                remaining);
        
        // Buffer for formatting stack traces
        BUFFER *wb = buffer_create(16384, NULL);
        
        // Print each unique stacktrace group
        Word_t stacktrace_idx = 0;
        size_t i = 0;
        
        // Get the first key from dict_counts (both Judy arrays have the same keys)
        for(size_t key_index = STACKTRACE_FIRST(&dict_counts, &stacktrace_idx);
             key_index;
             key_index = STACKTRACE_NEXT(&dict_counts, &stacktrace_idx)) {

            i++;
            STACKTRACE st = (STACKTRACE)stacktrace_idx;
            size_t dict_count = STACKTRACE_GET(&dict_counts, stacktrace_idx);
            size_t item_count = STACKTRACE_GET(&item_counts, stacktrace_idx);
            
            // Format stacktrace to buffer
            buffer_flush(wb);
            stacktrace_to_buffer(st, wb);
            
            fprintf(stderr, "\n > DICTIONARY DELAYED %zu: %zu items in %zu dictionaries accessed from:\n%s\n\n",
                    i, item_count, dict_count, buffer_tostring(wb));
        }
        
        // Clean up
        // Now collect and report information about dictionary items grouped by their creation stacktrace
            fprintf(stderr, "\n========= DICTIONARY ITEMS GROUPED BY CREATION STACKTRACE =========\n");
            
        // Loop through dictionaries to collect item stacktraces
        for(dict = survivors; dict; dict = dict->next) {
            // Iterate through all items and count by stacktrace
            DICTIONARY_ITEM *item;
            for(item = dict->items.list; item; item = item->next) {
                // Count each unique stacktrace in the item's array
                for (int i = 0; i < item->stacktraces.num_stacktraces; i++) {
                    if (item->stacktraces.stacktraces[i]) {
                        uintptr_t item_key = (uintptr_t)item->stacktraces.stacktraces[i];
                        size_t count = STACKTRACE_GET(&item_stacktrace_counts, item_key);
                        count++;
                        STACKTRACE_SET(&item_stacktrace_counts, item_key, count);
                    }
                }
            }
        }

        // Print report of items by stacktrace
        Word_t item_st_idx = 0;
        size_t j = 0;

        for(size_t key_index = STACKTRACE_FIRST(&item_stacktrace_counts, &item_st_idx);
             key_index;
             key_index = STACKTRACE_NEXT(&item_stacktrace_counts, &item_st_idx)) {

            j++;
            STACKTRACE st = (STACKTRACE)item_st_idx;
            size_t count = STACKTRACE_GET(&item_stacktrace_counts, item_st_idx);

            // Format stacktrace to buffer
            buffer_flush(wb);
            stacktrace_to_buffer(st, wb);

            fprintf(stderr, "\n > DICTIONARY ITEMS DELAYED %zu: %zu items accessed from:\n%s\n\n",
                    j, count, buffer_tostring(wb));
        }

        fprintf(stderr, "Total: %zu dictionaries\n", j);
        fprintf(stderr, "==================================================================\n");

        STACKTRACE_FREE(&dict_counts, NULL, NULL);
        STACKTRACE_FREE(&item_counts, NULL, NULL);
        STACKTRACE_FREE(&item_stacktrace_counts, NULL, NULL);
        
        buffer_free(wb);
    }
#endif

    // put back what is still referenced, in front of anything queued meanwhile
    if(survivors) {
        netdata_mutex_lock(&dictionaries_waiting_to_be_destroyed_mutex);
        survivors_last->next = dictionaries_waiting_to_be_destroyed;
        dictionaries_waiting_to_be_destroyed = survivors;
        netdata_mutex_unlock(&dictionaries_waiting_to_be_destroyed_mutex);
    }

    return remaining;
}

size_t cleanup_destroyed_dictionaries(bool shutdown)
{
    // a delete callback running inside a pass reaches here again on the same thread: let the running pass
    // finish (the cleanup mutex cannot tell: it is recursive on Windows)
    static __thread bool in_cleanup = false;
    if (in_cleanup)
        return 0;

    // One pass at a time. Other callers only try: whoever holds it is already doing the work.
    // Shutdown waits for a running pass, so that its count and report see everything.
    if (shutdown)
        netdata_mutex_lock(&dictionaries_cleanup_mutex);
    else if (netdata_mutex_trylock(&dictionaries_cleanup_mutex) != 0)
        return 0;

    in_cleanup = true;

    size_t freed, remaining;
    if(!shutdown)
        remaining = cleanup_destroyed_dictionaries_pass(false, &freed);
    else {
        // freeing a dictionary can queue nested ones from its delete callbacks: repeat until a pass frees
        // nothing, so that the count (and the report of that last pass) covers them too
        do {
            remaining = cleanup_destroyed_dictionaries_pass(true, &freed);
        } while(freed);
    }

    in_cleanup = false;
    netdata_mutex_unlock(&dictionaries_cleanup_mutex);
    return remaining;
}

// ----------------------------------------------------------------------------
// API internal checks

// Use the debug version from dictionary-debug.h
#define api_internal_check(dict, item, allow_null_dict, allow_null_item) dictionary_debug_internal_check(dict, item, allow_null_dict, allow_null_item)

#define api_is_name_good(dict, name, name_len) api_is_name_good_with_trace(dict, name, name_len, __FUNCTION__)
static bool api_is_name_good_with_trace(DICTIONARY *dict __maybe_unused, const char *name, ssize_t name_len __maybe_unused, const char *function __maybe_unused) {
    if(unlikely(!name)) {
        dictionary_internal_error(true, dict,
            "DICTIONARY: attempted to %s() with name = NULL on a dictionary",
            function);
        return false;
    }

    if(unlikely(!*name)) {
        dictionary_internal_error(true, dict,
            "DICTIONARY: attempted to %s() with empty name on a dictionary",
            function);
        return false;
    }

    size_t real_name_len = strnlen(name, KEY_LEN_MAX + 1);
    if(unlikely(real_name_len > KEY_LEN_MAX)) {
        dictionary_internal_error(true, dict,
            "DICTIONARY: attempted to %s() with a name longer than the maximum acceptable size %zu",
            function, (size_t)KEY_LEN_MAX);
        return false;
    }

    dictionary_internal_error(
        name_len > 0 && name_len != (ssize_t)real_name_len, dict,
        "DICTIONARY: attempted to %s() with a name of '%s', having length of %zu, "
        "but the supplied name_len = %ld",
        function,
        name,
        real_name_len,
        (long int) name_len);

    dictionary_internal_error(
        name_len <= 0 && name_len != -1, dict,
        "DICTIONARY: attempted to %s() with a name of '%s', having length of %zu, "
        "but the supplied name_len = %ld",
        function,
        name,
        real_name_len,
        (long int) name_len);

    return true;
}

// ----------------------------------------------------------------------------
// API - dictionary management

static DICTIONARY *dictionary_create_internal(DICT_OPTIONS options, struct dictionary_stats *stats, size_t fixed_size) {
    dictionary_init_aral();
    cleanup_destroyed_dictionaries(false);

    DICTIONARY *dict = aral_callocz(ar_dict);
    dict->options = options;
    dict->stats = stats;

    if((dict->options & DICT_OPTION_FIXED_SIZE) && !fixed_size) {
        dict->options &= ~DICT_OPTION_FIXED_SIZE;
        internal_fatal(true, "DICTIONARY: requested fixed size dictionary, without setting the size");
    }
    if(!(dict->options & DICT_OPTION_FIXED_SIZE) && fixed_size) {
        dict->options |= DICT_OPTION_FIXED_SIZE;
        internal_fatal(true, "DICTIONARY: set a fixed size for the items, without setting DICT_OPTION_FIXED_SIZE flag");
    }

    if(dict->options & DICT_OPTION_FIXED_SIZE)
        dict->value_aral = aral_by_size_acquire(fixed_size);
    else
        dict->value_aral = NULL;

//    if(!(dict->options & (DICT_OPTION_INDEX_JUDY|DICT_OPTION_INDEX_HASHTABLE)))
    dict->options |= DICT_OPTION_INDEX_JUDY;

    size_t dict_size = 0;
    dict_size += sizeof(DICTIONARY);
    dict_size += dictionary_locks_init(dict);
    dict_size += reference_counter_init(dict);
    dict_size += hashtable_init_unsafe(dict);

    dictionary_static_items_aral_init();
    pointer_index_init(dict);

    DICTIONARY_STATS_PLUS_MEMORY(dict, 0, dict_size, 0);

    return dict;
}

// Helper function to add a stacktrace to a dictionary
#ifdef FSANITIZE_ADDRESS
static inline void dict_add_stacktrace(DICTIONARY *dict) {
    stacktrace_array_add(&dict->stacktraces, 1);
}
#endif

DICTIONARY *dictionary_create_advanced(DICT_OPTIONS options, struct dictionary_stats *stats, size_t fixed_size) {
    DICTIONARY *dict = dictionary_create_internal(options, stats?stats:&dictionary_stats_category_other, fixed_size);

#ifdef FSANITIZE_ADDRESS
    // Initialize stacktrace tracking
    stacktrace_array_init(&dict->stacktraces);
    
    // Add the first stack trace at creation time
    dict_add_stacktrace(dict);
#endif

    DICTIONARY_STATS_DICT_CREATIONS_PLUS1(dict);
    dictionary_debug_track_dict(dict);
    return dict;
}

DICTIONARY *dictionary_create_view(DICTIONARY *master) {
    // Keep the MASTER alive for the whole view construction: we dereference it
    // and mutate its hooks across dictionary_create_internal(), which allocates
    // and takes locks. Without this, a concurrent dictionary_destroy(master)
    // could observe inflight == 0 and free the master (and its hooks) while we
    // are still building the view on top of it.
    dictionary_api_enter(master);

    DICTIONARY *dict = dictionary_create_internal(master->options, master->stats,
                                                  master->value_aral ? aral_requested_element_size(master->value_aral) : 0);

    dict->master = master;

    dictionary_hooks_allocate(master);

    if(unlikely(__atomic_load_n(&master->hooks->links, __ATOMIC_RELAXED)) < 1)
        fatal("DICTIONARY: attempted to create a view that has %d links", master->hooks->links);

    dict->hooks = master->hooks;
    __atomic_add_fetch(&master->hooks->links, 1, __ATOMIC_ACQUIRE);

#ifdef FSANITIZE_ADDRESS
    // Initialize stacktrace tracking
    stacktrace_array_init(&dict->stacktraces);
    
    // Add the first stack trace at creation time
    dict_add_stacktrace(dict);
#endif

    DICTIONARY_STATS_DICT_CREATIONS_PLUS1(dict);
    dictionary_debug_track_dict(dict);

    // matches dictionary_api_enter(master) above; the view now holds a hooks
    // link, and the master's lifetime past this point is the caller's
    dictionary_api_exit(master);

    return dict;
}

static void dictionary_flush_internal(DICTIONARY *dict) {
    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);

    DICTIONARY_ITEM *item = dict->items.list;
    while(item && !item_check_and_acquire(dict, item))
        item = item->next;

    while(item) {
        dict_item_del(dict, item_get_name(item), (ssize_t)item_get_name_len(item));

        DICTIONARY_ITEM *next = item->next;
        while(next && !item_check_and_acquire(dict, next))
            next = next->next;

        dict_item_release_and_check_if_it_is_deleted_and_can_be_removed_under_this_lock_mode(dict, item, DICTIONARY_LOCK_WRITE);
        item = next;
    }

    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);

    DICTIONARY_STATS_DICT_FLUSHES_PLUS1(dict);

    dictionary_garbage_collect(dict);
}

void dictionary_flush(DICTIONARY *dict) {
    if(unlikely(!dict))
        return;

    dictionary_api_enter(dict);
    dictionary_flush_internal(dict);
    dictionary_api_exit(dict);
}

size_t dictionary_destroy(DICTIONARY *dict) {
    cleanup_destroyed_dictionaries(false);

    if(!dict || unlikely(is_dictionary_destroyed(dict)))
        return 0;

    ll_recursive_lock(dict, DICTIONARY_LOCK_WRITE);

    DICTIONARY_STATS_DICT_DESTRUCTIONS_PLUS1(dict);

    size_t referenced_items = dictionary_referenced_items(dict);
    if(referenced_items) {
        dictionary_flush(dict);
        dictionary_queue_for_destruction(dict);

        dictionary_internal_error(
            true, dict,
            "DICTIONARY: delaying destruction of dictionary, because it has %d referenced items in it (%d total).",
            dict->referenced_items, dict->entries);

        ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);
        return 0;
    }

    // Publish the destroyed flag before reading the in-flight counter below.
    // Both are SEQ_CST, as is a caller's inflight++ / destroyed-flag check, so
    // the four operations are totally ordered and the two sides cannot miss
    // each other: either we observe the caller's increment and defer, or the
    // caller observes this flag and bails out. See dictionary-internals.h.
    dict_flag_set(dict, DICT_FLAG_DESTROYED);

    // Destroy the index while holding the items write lock.
    // This prevents a TOCTOU race: without this, a reader could pass the
    // is_dictionary_destroyed() check, then acquire an item via the index,
    // after we've decided to force-free all items.
    // By destroying the index here, any concurrent dictionary_get_and_acquire_item()
    // that acquires the index lock after this point will find an empty index.
    // This uses hashtable_destroy_unsafe(); the later cleanup path in
    // dictionary_free_all_resources() may invoke the same index teardown
    // again, so this relies on that full destruction flow being safe to repeat.
    dictionary_index_lock_wrlock(dict);
    hashtable_destroy_unsafe(dict);
    dictionary_index_wrlock_unlock(dict);

    // Re-check: a reader that held the index read lock during the destroy
    // above may have acquired an item before we got the index write lock.
    // Also refuse to free the object while any thread is inside the API - it
    // holds no item reference, but it is about to touch this object and the
    // locks that live in it. Both cases fall back to the deferred destruction
    // path, and cleanup_destroyed_dictionaries() frees once they drain.
    if(dictionary_referenced_items(dict) || dictionary_inflight(dict)) {
        dictionary_queue_for_destruction(dict);

        ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);
        return 0;
    }

    ll_recursive_unlock(dict, DICTIONARY_LOCK_WRITE);

    size_t freed;
    dictionary_free_all_resources(dict, &freed, true);

    return freed;
}

// ----------------------------------------------------------------------------
// SET an item to the dictionary

static DICTIONARY_ITEM *dictionary_set_and_acquire_item_internal(DICTIONARY *dict, const char *name, ssize_t name_len, void *value, size_t value_len, void *constructor_data) {
    if(unlikely(!api_is_name_good(dict, name, name_len)))
        return NULL;

    if(name_len == -1)
        name_len = (ssize_t)strnlen(name, KEY_LEN_MAX + 1);

    if(unlikely((size_t)name_len > KEY_LEN_MAX)) {
        dictionary_internal_error(true, dict,
                                  "DICTIONARY: tried to index a key of size %zu, but the maximum acceptable is %zu",
                                  (size_t)name_len, (size_t)KEY_LEN_MAX);
        return NULL;
    }

    if(unlikely(value_len > VALUE_LEN_MAX)) {
        dictionary_internal_error(true, dict,
                                  "DICTIONARY: tried to add an item of size %zu, but the maximum acceptable is %zu",
                                  value_len, (size_t)VALUE_LEN_MAX);
        return NULL;
    }

    api_internal_check(dict, NULL, false, true);

    if(unlikely(is_view_dictionary(dict)))
        fatal("DICTIONARY: this dictionary is a view, you cannot add items other than the ones from the master dictionary.");

    DICTIONARY_ITEM *item =
        dict_item_add_or_reset_value_and_acquire(dict, name, name_len, value, value_len, constructor_data, NULL);

    // NULL is a valid result: a concurrent dictionary_destroy() refuses the
    // insert under the index write lock. See dictionary.h.
    api_internal_check(dict, item, false, true);
    return item;
}

DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_set_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, void *value, size_t value_len, void *constructor_data) {
    if(unlikely(!dict)) return NULL;

    dictionary_api_enter(dict);
    DICTIONARY_ITEM *item =
        dictionary_set_and_acquire_item_internal(dict, name, name_len, value, value_len, constructor_data);
    dictionary_api_exit(dict);

    return item;
}

void *dictionary_set_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, void *value, size_t value_len, void *constructor_data) {
    DICTIONARY_ITEM *item = dictionary_set_and_acquire_item_advanced(dict, name, name_len, value, value_len, constructor_data);

    if(likely(item)) {
        void *v = item->shared->value;
        dictionary_acquired_item_release(dict, item);
        return v;
    }

    return NULL;
}

static DICTIONARY_ITEM *dictionary_view_set_and_acquire_item_internal(DICTIONARY *dict, const char *name, ssize_t name_len, DICTIONARY_ITEM *master_item) {
    if(unlikely(!api_is_name_good(dict, name, name_len)))
        return NULL;

    if(name_len == -1)
        name_len = (ssize_t)strnlen(name, KEY_LEN_MAX + 1);

    if(unlikely((size_t)name_len > KEY_LEN_MAX)) {
        dictionary_internal_error(true, dict,
                                  "DICTIONARY: tried to index a key of size %zu, but the maximum acceptable is %zu",
                                  (size_t)name_len, (size_t)KEY_LEN_MAX);
        return NULL;
    }

    api_internal_check(dict, NULL, false, true);

    if(unlikely(is_master_dictionary(dict)))
        fatal("DICTIONARY: this dictionary is a master, you cannot add items from other dictionaries.");

    garbage_collect_pending_deletes(dict);

    dictionary_acquired_item_dup(dict->master, master_item);
    DICTIONARY_ITEM *item = dict_item_add_or_reset_value_and_acquire(dict, name, name_len, NULL, 0, NULL, master_item);
    dictionary_acquired_item_release(dict->master, master_item);

    // NULL is a valid result; see dictionary_set_and_acquire_item_internal().
    api_internal_check(dict, item, false, true);
    return item;
}

DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_view_set_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, DICTIONARY_ITEM *master_item) {
    if(unlikely(!dict)) return NULL;

    dictionary_api_enter(dict);
    DICTIONARY_ITEM *item = dictionary_view_set_and_acquire_item_internal(dict, name, name_len, master_item);
    dictionary_api_exit(dict);

    return item;
}

void *dictionary_view_set_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, DICTIONARY_ITEM *master_item) {
    DICTIONARY_ITEM *item = dictionary_view_set_and_acquire_item_advanced(dict, name, name_len, master_item);

    if(likely(item)) {
        void *v = item->shared->value;
        dictionary_acquired_item_release(dict, item);
        return v;
    }

    return NULL;
}

// ----------------------------------------------------------------------------
// GET an item from the dictionary

static DICTIONARY_ITEM *dictionary_get_and_acquire_item_internal(DICTIONARY *dict, const char *name, ssize_t name_len) {
    if(unlikely(!api_is_name_good(dict, name, name_len)))
        return NULL;

    api_internal_check(dict, NULL, false, true);
    DICTIONARY_ITEM *item = dict_item_find_and_acquire(dict, name, name_len);
    api_internal_check(dict, item, false, true);
    return item;
}

DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_get_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len) {
    if(unlikely(!dict)) return NULL;

    dictionary_api_enter(dict);
    DICTIONARY_ITEM *item = dictionary_get_and_acquire_item_internal(dict, name, name_len);
    dictionary_api_exit(dict);

    return item;
}

void *dictionary_get_advanced(DICTIONARY *dict, const char *name, ssize_t name_len) {
    DICTIONARY_ITEM *item = dictionary_get_and_acquire_item_advanced(dict, name, name_len);

    if(likely(item)) {
        void *v = item->shared->value;
        dictionary_acquired_item_release(dict, item);
        return v;
    }

    return NULL;
}

// ----------------------------------------------------------------------------
// DUP/REL an item (increase/decrease its reference counter)

DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_item_acquire_if_not_deleted(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    if(unlikely(!dict || !item))
        return NULL;

    dictionary_api_enter(dict);
    bool acquired = item_check_and_acquire(dict, item);
    dictionary_api_exit(dict);

    if(unlikely(!acquired))
        return NULL;

    api_internal_check(dict, item, false, false);
    return item;
}

ALWAYS_INLINE
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_acquired_item_dup(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    // we allow the item to be NULL here
    api_internal_check(dict, item, false, true);

    if(likely(item)) {
        dictionary_api_enter(dict);
        item_acquire(dict, item);
        dictionary_api_exit(dict);

        api_internal_check(dict, item, false, false);
    }

    return item;
}

ALWAYS_INLINE
void dictionary_acquired_item_release(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    // we allow the item to be NULL here
    api_internal_check(dict, item, false, true);

    // no need to get a lock here
    // we pass the last parameter to reference_counter_release() as true
    // so that the release may get a write-lock if required to clean up

    if(likely(item)) {
        // the reference we are dropping is what kept this dictionary alive, so
        // hold it across the release itself
        dictionary_api_enter(dict);
        item_release(dict, item);
        dictionary_api_exit(dict);
    }
}

// ----------------------------------------------------------------------------
// get the name/value of an item

ALWAYS_INLINE
const char *dictionary_acquired_item_name(DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    return item_get_name(item);
}

ALWAYS_INLINE
void *dictionary_acquired_item_value(DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    if(likely(item))
        return item->shared->value;

    return NULL;
}

// True once the item's deletion has been published (see dictionary.h). Only for an item the caller holds a
// reference to, and only for master dictionaries (a view's item also depends on its master's deletion).
bool dictionary_acquired_item_is_deleted(DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    return item_flag_check(item, ITEM_FLAG_DELETED);
}

size_t dictionary_acquired_item_references(DICT_ITEM_CONST DICTIONARY_ITEM *item) {
    if(likely(item))
        return DICTIONARY_ITEM_REFCOUNT_GET_SOLE(item);

    return 0;
}

// ----------------------------------------------------------------------------
// DEL an item

static bool dictionary_del_internal(DICTIONARY *dict, const char *name, ssize_t name_len) {
    if(unlikely(!api_is_name_good(dict, name, name_len)))
        return false;

    api_internal_check(dict, NULL, false, true);

    if(unlikely(is_dictionary_destroyed(dict))) {
        internal_error(true, "DICTIONARY: attempted to delete item on a destroyed dictionary");
        return false;
    }

    return dict_item_del(dict, name, name_len);
}

bool dictionary_del_advanced(DICTIONARY *dict, const char *name, ssize_t name_len) {
    if(unlikely(!dict)) return false;

    dictionary_api_enter(dict);
    bool ret = dictionary_del_internal(dict, name, name_len);
    dictionary_api_exit(dict);

    return ret;
}
