// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_DICTIONARY_H
#define NETDATA_DICTIONARY_H 1

#include "../libnetdata.h"


/*
 * Netdata DICTIONARY features:
 *
 * CLONE or LINK
 * Names and Values in the dictionary can be cloned or linked.
 * In clone mode, the dictionary does all the memory management.
 * The default is clone for both names and values.
 * Set DICT_OPTION_NAME_LINK_DONT_CLONE to link names.
 * Set DICT_OPTION_VALUE_LINK_DONT_CLONE to link values.
 *
 * ORDERED
 * Items are ordered in the order they are added (new items are appended at the end).
 * You may reverse the order by setting the flag DICT_OPTION_ADD_IN_FRONT.
 *
 * LOOKUP
 * The dictionary uses JudyHS to maintain a very fast randomly accessible hash table.
 *
 * MULTI-THREADED and SINGLE-THREADED
 * Each dictionary may be single threaded (no locks), or multi-threaded (multiple readers or one writer).
 * The default is multi-threaded. Add the flag DICT_OPTION_SINGLE_THREADED for single-threaded.
 *
 * WALK-THROUGH and FOREACH traversal
 * The dictionary can be traversed on read or write mode, either with a callback (walkthrough) or with
 * a loop (foreach).
 *
 * In write mode traversal, the caller may delete only the current item, but may add as many items as needed.
 *
 */

#ifdef NETDATA_INTERNAL_CHECKS
#define DICT_WITH_STATS 1
#endif

#ifdef DICTIONARY_INTERNALS
#define DICTFE_CONST
#define DICT_ITEM_CONST
#else
#define DICTFE_CONST const
#define DICT_ITEM_CONST const
#endif

typedef struct dictionary DICTIONARY;
typedef struct dictionary_item DICTIONARY_ITEM;

typedef enum __attribute__((packed)) dictionary_options {
    DICT_OPTION_NONE                    = 0,        // the default is the opposite of all below
    DICT_OPTION_SINGLE_THREADED         = (1 << 0), // don't use any locks (default: use locks)
    DICT_OPTION_VALUE_LINK_DONT_CLONE   = (1 << 1), // don't copy the value, just point to the one provided (default: copy)
    DICT_OPTION_NAME_LINK_DONT_CLONE    = (1 << 2), // don't copy the name, just point to the one provided (default: copy)
    DICT_OPTION_DONT_OVERWRITE_VALUE    = (1 << 3), // don't overwrite values of dictionary items (default: overwrite)
    DICT_OPTION_ADD_IN_FRONT            = (1 << 4), // add dictionary items at the front of the linked list (default: at the end)
    DICT_OPTION_FIXED_SIZE              = (1 << 5), // the items of the dictionary have a fixed size
    DICT_OPTION_INDEX_JUDY              = (1 << 6), // the default, if no other indexing is set
//    DICT_OPTION_INDEX_HASHTABLE         = (1 << 7), // use SIMPLE_HASHTABLE for indexing
} DICT_OPTIONS;

struct dictionary_stats {
    const char *name;               // the name of the category

    struct {
        PAD64(size_t) active;              // the number of active dictionaries
        PAD64(size_t) deleted;             // the number of dictionaries queued for destruction
    } dictionaries;

    struct {
        PAD64(long) entries;               // active items in the dictionary
        PAD64(long) pending_deletion;      // pending deletion items in the dictionary
        PAD64(long) referenced;            // referenced items in the dictionary
    } items;

    struct {
        PAD64(size_t) creations;           // dictionary creations
        PAD64(size_t) destructions;        // dictionary destructions
        PAD64(size_t) flushes;             // dictionary flushes
        PAD64(size_t) traversals;          // dictionary foreach
        PAD64(size_t) walkthroughs;        // dictionary walkthrough
        PAD64(size_t) garbage_collections; // dictionary garbage collections
        PAD64(size_t) searches;            // item searches
        PAD64(size_t) inserts;             // item inserts
        PAD64(size_t) resets;              // item resets
        PAD64(size_t) deletes;             // item deletes
    } ops;

    struct {
        PAD64(size_t) inserts;             // number of times the insert callback is called
        PAD64(size_t) conflicts;           // number of times the conflict callback is called
        PAD64(size_t) reacts;              // number of times the react callback is called
        PAD64(size_t) deletes;             // number of times the delete callback is called
    } callbacks;

    // memory
    struct {
        PAD64(ssize_t) index;              // bytes of keys indexed (indication of the index size)
        PAD64(ssize_t) values;             // bytes of caller structures
        PAD64(ssize_t) dict;               // bytes of the structures dictionary needs
    } memory;

    // spin locks
    struct {
        PAD64(size_t) use_spins;           // number of times a reference to item had to spin to acquire it or ignore it
        PAD64(size_t) search_spins;        // number of times a successful search result had to be thrown away
        PAD64(size_t) insert_spins;        // number of times an insertion to the hash table had to be repeated
        PAD64(size_t) delete_spins;        // number of times a deletion had to spin to get a decision
    } spin_locks;
};

// Create a dictionary
#define dictionary_create(options) dictionary_create_advanced(options, NULL, 0)
DICTIONARY *dictionary_create_advanced(DICT_OPTIONS options, struct dictionary_stats *stats, size_t fixed_size);

// Create a view on a dictionary
DICTIONARY *dictionary_create_view(DICTIONARY *master);

// ----------------------------------------------------------------------------
// Callback registration - CONSTRUCTION TIME ONLY
//
// All four dictionary_register_*_callback() functions below must be called on
// the creating thread, before the DICTIONARY * is published to any other
// thread. They are NOT thread-safe and are NOT protected against a concurrent
// dictionary_destroy():
//   - they write dict->hooks without holding any of the dictionary's locks;
//   - dictionary_register_conflict_callback() additionally performs a
//     non-atomic read-modify-write on dict->options.
// Registering a callback on a dictionary that other threads can already reach
// is a data race, regardless of what those threads are doing with it.

// an insert callback to be called just after an item is added to the dictionary
// this callback is called while the dictionary is write locked!
typedef void (*dict_cb_insert_t)(const DICTIONARY_ITEM *item, void *value, void *data);
void dictionary_register_insert_callback(DICTIONARY *dict, dict_cb_insert_t insert_callback, void *data);

// a delete callback, called before an existing value is replaced and before the last reference to the shared
// value is freed; it may run with or without the dictionary write lock held
typedef void (*dict_cb_delete_t)(const DICTIONARY_ITEM *item, void *value, void *data);
void dictionary_register_delete_callback(DICTIONARY *dict, dict_cb_delete_t delete_callback, void *data);

// Called when DICT_OPTION_DONT_OVERWRITE_VALUE is set and the item already exists. The dictionary keeps
// old_value and does not overwrite it; the callback receives both values and may merge new_value into
// old_value. It should return true if it updated the value (this increases the dictionary version).
typedef bool (*dict_cb_conflict_t)(const DICTIONARY_ITEM *item, void *old_value, void *new_value, void *data);
void dictionary_register_conflict_callback(DICTIONARY *dict, dict_cb_conflict_t conflict_callback, void *data);

// a reaction callback, called after an item is inserted or replaced, or after a conflict callback returns true,
// once the constructors have finished and the dictionary is no longer write locked
typedef void (*dict_cb_react_t)(const DICTIONARY_ITEM *item, void *value, void *data);
void dictionary_register_react_callback(DICTIONARY *dict, dict_cb_react_t react_callback, void *data);

// Destroy a dictionary
// Returns the number of bytes freed
// The returned value will not include name/key sizes
// Registered delete callbacks will be run for each item in the dictionary.
size_t dictionary_destroy(DICTIONARY *dict);

// Empties a dictionary
// Referenced items will survive, but are not offered anymore.
// Registered delete callbacks will be run for each item in the dictionary.
void dictionary_flush(DICTIONARY *dict);

void dictionary_version_increment(DICTIONARY *dict);

void dictionary_garbage_collect(DICTIONARY *dict);

// like dictionary_garbage_collect(), but the victims' delete callbacks are
// delivered OUTSIDE the dictionary locks (use when the delete callback can
// take mutexes or deliver results to waiters); not supported on views
size_t dictionary_garbage_collect_and_deliver(DICTIONARY *dict);

size_t cleanup_destroyed_dictionaries(bool shutdown);

// Report on allocated dictionaries - used during Address Sanitizer builds
void dictionary_print_still_allocated_stacktraces(void);

// ----------------------------------------------------------------------------
// Set an item in a master dictionary (views: see dictionary_view_set*() below)
//
// - if no item with this name exists, create one
// - if one exists:
//     a) without DICT_OPTION_DONT_OVERWRITE_VALUE, replace its value (the delete callback runs on the old
//        value, then the insert callback on the new one)
//     b) with it, keep the existing value. If a conflict callback is registered, it receives the new value
//        and may merge it into the existing one.
//
// Values are copied unless DICT_OPTION_VALUE_LINK_DONT_CLONE is set; names are copied unless
// DICT_OPTION_NAME_LINK_DONT_CLONE is set. Copied memory is owned by the dictionary.
//
// Copied values: a NULL value with value_len > 0 allocates zeroed memory; value_len == 0 stores NULL.
// Linked values: the pointer is stored as given, even when value_len == 0.
//
// The set family MAY REFUSE THE INSERT: if another thread is destroying the
// dictionary, nothing is inserted. How that is reported depends on the form:
//
//   dictionary_set_and_acquire_item*() / dictionary_view_set_and_acquire_item*() - return NULL
//       on failure and an acquired item on success, so they are the forms that tell success from
//       failure. Callers that can race a dictionary_destroy() must check it. They do not tell refusal
//       from invalid input (bad or over-long name, over-long value): both return NULL. On a view, if the
//       name is already bound to a different master item, the existing binding is kept (an error is
//       logged) and that item is returned, so a non-NULL result does not prove the requested binding. The
//       API cannot confirm it either: the view item is a separate object, and distinct master items can
//       have equal or NULL values.
//   dictionary_set() / dictionary_set_advanced() / dictionary_view_set() / dictionary_view_set_advanced() -
//       return the item's value, so NULL is AMBIGUOUS: failure, or success with a NULL value (e.g. a
//       copied value set with value_len == 0). Use the *_and_acquire_item*() form to tell them apart.
//
// Concurrency contract for dictionary_destroy():
//   Safe   - other threads already inside the dictionary API (a set/get/del
//            call, or a traversal between dfe_start and dfe_done). They are
//            counted, and destruction is deferred until they leave;
//            cleanup_destroyed_dictionaries() frees the dictionary afterwards.
//   Unsafe - a thread holding a DICTIONARY * that has not entered the API yet.
//            Nothing inside the dictionary can see such a thread, so the caller
//            owns that lifetime.
//   Unsafe - two threads calling dictionary_destroy() on the same dictionary.
//            dictionary_destroy() is SINGLE-OWNER: exactly one thread may end a
//            dictionary's life, and it must be externally serialized against any
//            other destroy of the same object. Concurrent destroys are a
//            double-free-class caller error, not something the dictionary
//            detects: both can pass the destroyed-flag check and one can free
//            the object while the other is blocked on its write lock.
#define dictionary_set(dict, name, value, value_len) dictionary_set_advanced(dict, name, -1, value, value_len, NULL)
void *dictionary_set_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, void *value, size_t value_len, void *constructor_data);

#define dictionary_set_and_acquire_item(dict, name, value, value_len) dictionary_set_and_acquire_item_advanced(dict, name, -1, value, value_len, NULL)
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_set_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, void *value, size_t value_len, void *constructor_data);

// set an item in a dictionary view
#define dictionary_view_set_and_acquire_item(dict, name, master_item) dictionary_view_set_and_acquire_item_advanced(dict, name, -1, master_item)
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_view_set_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, DICT_ITEM_CONST DICTIONARY_ITEM *master_item);
#define dictionary_view_set(dict, name, master_item) dictionary_view_set_advanced(dict, name, -1, master_item)
void *dictionary_view_set_advanced(DICTIONARY *dict, const char *name, ssize_t name_len, DICT_ITEM_CONST DICTIONARY_ITEM *master_item);

// ----------------------------------------------------------------------------
// Get an item from the dictionary
// dictionary_get() returns the item's value. NULL does not prove the key is absent: a present item can have a
// NULL value. To test presence, use dictionary_get_and_acquire_item() and release the item with
// dictionary_acquired_item_release() when done.

#define dictionary_get(dict, name) dictionary_get_advanced(dict, name, -1)
void *dictionary_get_advanced(DICTIONARY *dict, const char *name, ssize_t name_len);

#define dictionary_get_and_acquire_item(dict, name) dictionary_get_and_acquire_item_advanced(dict, name, -1)
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_get_and_acquire_item_advanced(DICTIONARY *dict, const char *name, ssize_t name_len);


// ----------------------------------------------------------------------------
// Delete an item from the dictionary
// returns true if the item was found and has been deleted
// returns false if the item was not found in the index

#define dictionary_del(dict, name) dictionary_del_advanced(dict, name, -1)
bool dictionary_del_advanced(DICTIONARY *dict, const char *name, ssize_t name_len);

// ----------------------------------------------------------------------------
// reference counters management

void dictionary_acquired_item_release(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item);

// Acquire a reference on an item reached through a secondary index rather than
// through a dictionary lookup, so its value stays alive until it is released.
// Returns NULL if the item is deleted or is currently being deleted.
//
// Unlike dictionary_acquired_item_dup(), the caller does not need to already
// hold a reference. It MUST however serialize this call against the item's
// removal from that secondary index, so the item memory is still valid here:
// holding a dictionary lock is NOT enough, because dict_item_free_with_hooks()
// runs after item_linked_list_remove() has released the items write lock.
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_item_acquire_if_not_deleted(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item);

DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_acquired_item_dup(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *item);

const char *dictionary_acquired_item_name(DICT_ITEM_CONST DICTIONARY_ITEM *item);
void *dictionary_acquired_item_value(DICT_ITEM_CONST DICTIONARY_ITEM *item);

size_t dictionary_acquired_item_references(DICT_ITEM_CONST DICTIONARY_ITEM *item);

// Whether an item the caller holds a reference to has been deleted (removed from the index, or the dictionary
// flushed or destroyed). The flag is published just after the index removal, so a check racing a deletion can
// still see false: callers use it to stop reusing an item they hold, exactly as a lookup racing the deletion
// could still have returned it. Master dictionaries only.
bool dictionary_acquired_item_is_deleted(DICT_ITEM_CONST DICTIONARY_ITEM *item);

// ----------------------------------------------------------------------------
// Traverse (walk through) the items of the dictionary.
// The order of traversal is currently the order of insertion.
//
// The callback function may return a negative number to stop the traversal,
// in which case that negative value is returned to the caller.
//
// If all callback calls return zero or positive numbers, the sum of all of
// them is returned to the caller.
//
// You cannot alter the dictionary from inside a dictionary_walkthrough_read() - deadlock!
// You can only delete the current item from inside a dictionary_walkthrough_write() - you can add as many as you want.
//
typedef int (*dict_walkthrough_callback_t)(const DICTIONARY_ITEM *item, void *value, void *data);

#define dictionary_walkthrough_read(dict, callback, data) dictionary_walkthrough_rw(dict, 'r', callback, data)
#define dictionary_walkthrough_write(dict, callback, data) dictionary_walkthrough_rw(dict, 'w', callback, data)
int dictionary_walkthrough_rw(DICTIONARY *dict, char rw, dict_walkthrough_callback_t walkthrough_callback, void *data);

typedef int (*dict_item_comparator_t)(const DICTIONARY_ITEM **item1, const DICTIONARY_ITEM **item2);

#define dictionary_sorted_walkthrough_read(dict, callback, data) dictionary_sorted_walkthrough_rw(dict, 'r', callback, data, NULL)
#define dictionary_sorted_walkthrough_write(dict, callback, data) dictionary_sorted_walkthrough_rw(dict, 'w', callback, data, NULL)
int dictionary_sorted_walkthrough_rw(DICTIONARY *dict, char rw, dict_walkthrough_callback_t walkthrough_callback, void *data, dict_item_comparator_t item_comparator_callback);

// ----------------------------------------------------------------------------
// Traverse with foreach
//
// Use like this:
//
//  DICTFE dfe = {};
//  for(MY_ITEM *item = dfe_start_read(&dfe, dict); item ; item = dfe_next(&dfe)) {
//     // do things with the item and its dfe.name
//  }
//  dfe_done(&dfe);
//
// You cannot alter the dictionary from within a dfe_read_start() - deadlock!
// You can only delete the current item from inside a dfe_start_write() - you can add as many as you want.
//

#define DICTIONARY_LOCK_READ      'r'
#define DICTIONARY_LOCK_WRITE     'w'
#define DICTIONARY_LOCK_REENTRANT 'z'

void dictionary_write_lock(DICTIONARY *dict);
void dictionary_write_unlock(DICTIONARY *dict);

typedef DICTFE_CONST struct dictionary_foreach {
    DICTIONARY *dict; // the dictionary upon we work

    DICTIONARY_ITEM *item;      // the item we work on, to remember the position we are at
                                // this can be used with dictionary_acquired_item_dup() to
                                // acquire the currently working item.

    const char *name;           // the dictionary name of the last item used
    void *value;                // the dictionary value of the last item used
                                // same as the return value of dictfe_start() and dictfe_next()

    size_t counter;             // counts the number of iterations made, starting from zero

    char rw;                    // the lock mode 'r' or 'w'
    bool locked;                // true when the dictionary is locked
} DICTFE;

#define dfe_start_read(dict, value) dfe_start_rw(dict, value, DICTIONARY_LOCK_READ)
#define dfe_start_write(dict, value) dfe_start_rw(dict, value, DICTIONARY_LOCK_WRITE)
#define dfe_start_reentrant(dict, value) dfe_start_rw(dict, value, DICTIONARY_LOCK_REENTRANT)

#define dfe_start_rw(dictionary, ptr, mode)                                                         \
        do {                                                                                        \
            /* automatically cleanup DFE, to allow using return from within the loop */             \
            DICTFE _cleanup_(dictionary_foreach_done) ptr ## _dfe = (DICTFE){                       \
                .dict = (dictionary),                                                               \
                .item = NULL,                                                                       \
                .name = NULL,                                                                       \
                .value = NULL,                                                                      \
                .counter = 0,                                                                       \
                .rw = (mode),                                                                       \
                .locked = false,                                                                    \
            };                                                                                      \
            (void)(ptr); /* needed to avoid warning when looping without using this */              \
            for((ptr) = dictionary_foreach_start_rw(&ptr ## _dfe);                                  \
                (ptr ## _dfe.item) || (ptr) ;                                                       \
                (ptr) = dictionary_foreach_next(&ptr ## _dfe))                                      \
            {

#define dfe_done(value)                                                                             \
            }                                                                                       \
        } while(0)

#define dfe_unlock(value) dictionary_foreach_unlock(&value ## _dfe)

void *dictionary_foreach_start_rw(DICTFE *dfe);
void *dictionary_foreach_next(DICTFE *dfe);
void  dictionary_foreach_done(DICTFE *dfe);
void  dictionary_foreach_unlock(DICTFE *dfe);

// Traverse with acquired items, for callers that keep the items or do long work between them. No lock is held between
// the steps, and there is nothing to close: a traversal can end anywhere.
//
// Returns the next item of the list that is not deleted, acquired, or NULL at the end. A NULL `after` gives the first.
// The caller MUST hold `after`, an item of this dictionary, and still holds it afterwards: release both with
// dictionary_acquired_item_release(). `after` may have been deleted in the meantime. Items that were appended in the
// meantime are found. A NULL, an empty and a destroyed dictionary have no items.
DICT_ITEM_CONST DICTIONARY_ITEM *dictionary_acquired_item_next(DICTIONARY *dict, DICT_ITEM_CONST DICTIONARY_ITEM *after);

// ----------------------------------------------------------------------------
// Get statistics about the dictionary

size_t dictionary_version(DICTIONARY *dict);
size_t dictionary_entries(DICTIONARY *dict);
size_t dictionary_referenced_items(DICTIONARY *dict);
size_t dictionary_pending_deletes(DICTIONARY *dict);

// for all cases that the caller does not provide a stats structure, this is where they are accumulated.
extern struct dictionary_stats dictionary_stats_category_other;

int dictionary_unittest(size_t entries);
int dictionary_unittest_benchmark(void);

#endif /* NETDATA_DICTIONARY_H */
