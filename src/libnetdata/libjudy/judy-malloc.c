// SPDX-License-Identifier: GPL-3.0-or-later

#include "judy-malloc.h"

// --------------------------------------------------------------------------------------------------------------------
// Judy using ARAL

#define MAX_JUDY_SIZE_TO_ARAL 24
static bool judy_sizes_config[MAX_JUDY_SIZE_TO_ARAL + 1] = {
    [3] = true,
    [4] = true,
    [5] = true,
    [6] = true,
    [7] = true,
    [8] = true,
    [10] = true,
    [11] = true,
    [15] = true,
    [23] = true,
};
static ARAL *judy_sizes_aral[MAX_JUDY_SIZE_TO_ARAL + 1] = { 0 };

struct aral_statistics judy_sizes_aral_statistics = { 0 };

static void aral_judy_init(void) {
    for(size_t Words = 0; Words <= MAX_JUDY_SIZE_TO_ARAL; Words++)
        if(judy_sizes_config[Words]) {
            char buf[30+1];
            snprintfz(buf, sizeof(buf) - 1, "judy-%zu", Words * sizeof(Word_t));
            judy_sizes_aral[Words] = aral_create(
                buf,
                Words * sizeof(Word_t),
                0,
                0,
                &judy_sizes_aral_statistics,
                NULL, NULL, false, false, false);
        }
}

size_t judy_aral_free_bytes(void) {
    return aral_free_bytes_from_stats(&judy_sizes_aral_statistics);
}

size_t judy_aral_structures(void) {
    return aral_structures_bytes_from_stats(&judy_sizes_aral_statistics);
}

struct aral_statistics *judy_aral_statistics(void) {
    return &judy_sizes_aral_statistics;
}

static ARAL *judy_size_aral(Word_t Words) {
    if(Words <= MAX_JUDY_SIZE_TO_ARAL)
        return judy_sizes_aral[Words];

    return NULL;
}

// --------------------------------------------------------------------------------------------------------------------
// Judy memory tracking

static __thread int64_t judy_allocated = 0;

ALWAYS_INLINE void JudyAllocThreadPulseReset(void) {
    judy_allocated = 0;
}

ALWAYS_INLINE int64_t JudyAllocThreadPulseGetAndReset(void) {
    int64_t rc = judy_allocated;
    judy_allocated = 0;
    return rc;
}

// --------------------------------------------------------------------------------------------------------------------
// Per-thread stash of freed nodes
//
// All threads share one ARAL per node size, so they compete for its locks on every allocation. Each thread keeps a few
// of the nodes it frees for its next allocations. For the ARAL (and its statistics) these nodes are still in use.

#ifndef FSANITIZE_ADDRESS // let the sanitizer see every free
#define JUDY_STASH_SIZE 32 // per node size; what does not fit goes back to the ARAL

typedef struct judy_stash {
    uint32_t used;
    void *items[JUDY_STASH_SIZE];
} JUDY_STASH;

static __thread JUDY_STASH judy_stash[MAX_JUDY_SIZE_TO_ARAL + 1];
static __thread bool judy_stash_closed = false;

static ALWAYS_INLINE void *judy_stash_get(Word_t Words) {
    JUDY_STASH *st = &judy_stash[Words];
    return st->used ? st->items[--st->used] : NULL;
}

static ALWAYS_INLINE bool judy_stash_put(Word_t Words, void *ptr) {
    JUDY_STASH *st = &judy_stash[Words];

#ifdef NETDATA_INTERNAL_CHECKS
    for(uint32_t i = 0; i < st->used; i++)
        internal_fatal(st->items[i] == ptr, "JUDY: node freed twice");
#endif

    // only threads that will run judy_stash_thread_cleanup() when they exit may keep nodes
    if(unlikely(!ptr || st->used >= JUDY_STASH_SIZE || judy_stash_closed || !nd_thread_self()))
        return false;

    st->items[st->used++] = ptr;
    return true;
}

static void judy_stash_thread_cleanup(void) {
    // the cleanups that run after this one free Judy arrays too, and nothing would release what they stash
    judy_stash_closed = true;

    for(size_t Words = 0; Words <= MAX_JUDY_SIZE_TO_ARAL; Words++) {
        JUDY_STASH *st = &judy_stash[Words];
        while(st->used)
            aral_freez(judy_sizes_aral[Words], st->items[--st->used]);
    }
}
#else
static ALWAYS_INLINE void *judy_stash_get(Word_t Words __maybe_unused) { return NULL; }
static ALWAYS_INLINE bool judy_stash_put(Word_t Words __maybe_unused, void *ptr __maybe_unused) { return false; }
#endif

// --------------------------------------------------------------------------------------------------------------------
// Judy API

inline Word_t JudyMalloc(Word_t Words)
{
    Word_t Addr;

    ARAL *ar = judy_size_aral(Words);
    if (ar) {
        void *ptr = judy_stash_get(Words);
        Addr = (Word_t)(ptr ? ptr : aral_mallocz(ar));
    }
    else
        Addr = (Word_t)mallocz(Words * sizeof(Word_t));

    judy_allocated += Words * sizeof(Word_t);

    return(Addr);
}

inline void JudyFree(void * PWord, Word_t Words) {
    ARAL *ar = judy_size_aral(Words);
    if (ar) {
        if (!judy_stash_put(Words, PWord))
            aral_freez(ar, PWord);
    }
    else
        freez(PWord);

    judy_allocated -= Words * sizeof(Word_t);
}

Word_t JudyMallocVirtual(Word_t Words) {
    return JudyMalloc(Words);
}

void JudyFreeVirtual(void * PWord, Word_t Words) {
    JudyFree(PWord, Words);
}

// --------------------------------------------------------------------------------------------------------------------
// initialization

void libjudy_malloc_init(void) {
    // IMPORTANT: this is not called on external plugins
    // the allocator should run even if this is not called

    aral_judy_init();

#ifndef FSANITIZE_ADDRESS
    nd_thread_register_cleanup(judy_stash_thread_cleanup);
#endif
}

// --------------------------------------------------------------------------------------------------------------------
// unit test

#define JUDY_UNITTEST_NODES 100 // more than a thread keeps
#define JUDY_UNITTEST_REUSE 10  // fewer than a thread keeps

struct judy_unittest {
    void *nodes[MAX_JUDY_SIZE_TO_ARAL + 1][JUDY_UNITTEST_NODES]; // allocated by another thread
    int64_t accounted;
    size_t used_bytes;
    size_t used_bytes_reuse;
};

static size_t judy_unittest_used_bytes(void) {
    return aral_used_bytes_from_stats(&judy_sizes_aral_statistics);
}

static void judy_unittest_alloc(struct judy_unittest *t, size_t count) {
    for(Word_t Words = 1; Words <= MAX_JUDY_SIZE_TO_ARAL; Words++)
        for(size_t i = 0; i < count; i++) {
            t->nodes[Words][i] = (void *)JudyMalloc(Words);
            memset(t->nodes[Words][i], (int)i, Words * sizeof(Word_t));
        }
}

static void judy_unittest_free(struct judy_unittest *t, size_t count) {
    for(Word_t Words = 1; Words <= MAX_JUDY_SIZE_TO_ARAL; Words++)
        for(size_t i = 0; i < count; i++)
            JudyFree(t->nodes[Words][i], Words);
}

static void judy_unittest_thread(void *arg) {
    struct judy_unittest *t = arg;

    judy_unittest_free(t, JUDY_UNITTEST_NODES);

    JudyAllocThreadPulseReset();
    judy_unittest_alloc(t, JUDY_UNITTEST_NODES);
    judy_unittest_free(t, JUDY_UNITTEST_NODES);
    t->accounted = JudyAllocThreadPulseGetAndReset();
    t->used_bytes = judy_unittest_used_bytes();

    // these come from the stash, so the ARALs give nothing
    judy_unittest_alloc(t, JUDY_UNITTEST_REUSE);
    t->used_bytes_reuse = judy_unittest_used_bytes();
    judy_unittest_free(t, JUDY_UNITTEST_REUSE);

    // freed when the thread exits, after the cleanup of the stash
    for(size_t i = 0; i < 100; i++) {
        char key[20];
        snprintfz(key, sizeof(key), "key %zu", i);
        thread_cache_entry_get_or_set(key, -1, t, NULL);
    }
}

int judy_malloc_unittest(void) {
    int errors = 0;
    struct judy_unittest *t = callocz(1, sizeof(*t));

    fprintf(stderr, "\nTesting that threads return the Judy nodes they keep...\n");

    size_t used = judy_unittest_used_bytes();
    judy_unittest_alloc(t, JUDY_UNITTEST_NODES);
    judy_unittest_free(t, JUDY_UNITTEST_NODES);
    if(judy_unittest_used_bytes() != used) {
        fprintf(stderr, " > FAILED: the main thread keeps nodes\n");
        errors++;
    }

    for(size_t i = 0; i < 10 ; i++) {
        judy_unittest_alloc(t, JUDY_UNITTEST_NODES);

        ND_THREAD *th = nd_thread_create("UT_JUDY", NETDATA_THREAD_OPTION_DONT_LOG, judy_unittest_thread, t);
        if(!th) {
            fprintf(stderr, " > FAILED: cannot create the test thread\n");
            judy_unittest_free(t, JUDY_UNITTEST_NODES);
            errors++;
            break;
        }
        if(nd_thread_join(th)) {
            // the thread may still use t: do not free it
            fprintf(stderr, " > FAILED: cannot join the test thread\n");
            return 1;
        }

        if(t->accounted) {
            fprintf(stderr, " > FAILED: %" PRId64 " bytes accounted after freeing everything\n", t->accounted);
            errors++;
        }

#ifndef FSANITIZE_ADDRESS
        if(t->used_bytes <= used) {
            fprintf(stderr, " > FAILED: the thread did not keep any nodes\n");
            errors++;
        }

        if(t->used_bytes_reuse != t->used_bytes) {
            fprintf(stderr, " > FAILED: the thread did not reuse the nodes it kept\n");
            errors++;
        }
#endif

        if(judy_unittest_used_bytes() != used) {
            fprintf(stderr, " > FAILED: %zu bytes in use after the thread exited, expected %zu\n",
                    judy_unittest_used_bytes(), used);
            errors++;
            break;
        }
    }

    freez(t);
    fprintf(stderr, "%s\n", errors ? " > FAILED" : " > OK");
    return errors ? 1 : 0;
}

