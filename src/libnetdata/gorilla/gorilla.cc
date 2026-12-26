// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/common.h"
#include "gorilla.h"

#include <cassert>
#include <climits>
#include <cstdio>
#include <cstring>

using std::size_t;

template <typename T>
static constexpr size_t bit_size() noexcept
{
    static_assert((sizeof(T) * CHAR_BIT) == 32 || (sizeof(T) * CHAR_BIT) == 64,
                  "Word size should be 32 or 64 bits.");
    return (sizeof(T) * CHAR_BIT);
}

static uint32_t gorilla_buffer_nbytes(uint32_t nbits) {
    uint32_t slots = (nbits + RRDENG_GORILLA_32BIT_SLOT_BITS - 1) / RRDENG_GORILLA_32BIT_SLOT_BITS;
    assert(slots > 0 && slots <= RRDENG_GORILLA_32BIT_BUFFER_SLOTS);

    // this is needed to avoid heap buffer overflow in bit_buffer_read()
    if(slots < RRDENG_GORILLA_32BIT_BUFFER_SLOTS)
        slots++;

    return slots * RRDENG_GORILLA_32BIT_SLOT_BYTES;
}

static constexpr size_t gorilla_buffer_data_bits(size_t n) {
    return (n * bit_size<uint32_t>()) - (sizeof(gorilla_header_t) * CHAR_BIT);
}

static bool gorilla_disk_buffer_has_valid_nbits(const gorilla_buffer_t *gbuf) {
    return gbuf->header.nbits < gorilla_buffer_data_bits(RRDENG_GORILLA_32BIT_BUFFER_SLOTS);
}

static uint32_t gorilla_data_word_load(const uint32_t *word)
{
    return __atomic_load_n(word, __ATOMIC_RELAXED);
}

static void gorilla_data_word_store(uint32_t *word, uint32_t value)
{
    __atomic_store_n(word, value, __ATOMIC_RELAXED);
}

static void gorilla_data_word_or(uint32_t *word, uint32_t value)
{
    __atomic_fetch_or(word, value, __ATOMIC_RELAXED);
}

static void bit_buffer_write(uint32_t *buf, size_t pos, uint32_t v, size_t nbits)
{
    assert(nbits > 0 && nbits <= bit_size<uint32_t>());

    const size_t index = pos / bit_size<uint32_t>();
    const size_t offset = pos % bit_size<uint32_t>();

    if (offset == 0) {
        gorilla_data_word_store(&buf[index], v);
    } else {
        const size_t remaining_bits = bit_size<uint32_t>() - offset;

        // write the lower part of the value
        const uint32_t low_bits_mask = ((uint32_t) 1 << remaining_bits) - 1;
        const uint32_t lowest_bits_in_value = v & low_bits_mask;
        gorilla_data_word_or(&buf[index], lowest_bits_in_value << offset);

        if (nbits > remaining_bits) {
            // write the upper part of the value
            const uint32_t high_bits_mask = ~low_bits_mask;
            const uint32_t highest_bits_in_value = (v & high_bits_mask) >> (remaining_bits);
            gorilla_data_word_store(&buf[index + 1], highest_bits_in_value);
        }
    }
}

static void bit_buffer_read(const uint32_t *buf, size_t pos, uint32_t *v, size_t nbits)
{
    assert(nbits > 0 && nbits <= bit_size<uint32_t>());

    const size_t index = pos / bit_size<uint32_t>();
    const size_t offset = pos % bit_size<uint32_t>();

    if (offset == 0) {
        uint32_t word = gorilla_data_word_load(&buf[index]);
        *v = (nbits == bit_size<uint32_t>()) ?
                    word :
                    word & (((uint32_t) 1 << nbits) - 1);
    } else {
        const size_t remaining_bits = bit_size<uint32_t>() - offset;

        // extract the lower part of the value
        uint32_t word = gorilla_data_word_load(&buf[index]);
        if (nbits < remaining_bits) {
            *v = (word >> offset) & (((uint32_t) 1 << nbits) - 1);
        } else {
            *v = (word >> offset) & (((uint32_t) 1 << remaining_bits) - 1);
            nbits -= remaining_bits;
            word = gorilla_data_word_load(&buf[index + 1]);
            *v |= (word & (((uint32_t) 1 << nbits) - 1)) << remaining_bits;
        }
    }
}

gorilla_writer_t gorilla_writer_init(gorilla_buffer_t *gbuf, size_t n)
{
    gorilla_writer_t gw = gorilla_writer_t {
        .head_buffer = gbuf,
        .last_buffer = NULL,
        .prev_number = 0,
        .prev_xor_lzc = 0,
        .capacity = 0
    };

    gorilla_writer_add_buffer(&gw, gbuf, n);
    return gw;
}

void gorilla_writer_add_buffer(gorilla_writer_t *gw, gorilla_buffer_t *gbuf, size_t n)
{
    gbuf->header.next = NULL;
    gbuf->header.entries = 0;
    gbuf->header.nbits = 0;

    uint32_t capacity = gorilla_buffer_data_bits(n);

    gw->prev_number = 0;
    gw->prev_xor_lzc = 0;
    gw->capacity = capacity;

    // publishes the new buffer's header and the old buffer's final entries to
    // readers that acquire-load next
    if (gw->last_buffer)
        __atomic_store_n(&gw->last_buffer->header.next, gbuf, __ATOMIC_RELEASE);

    __atomic_store_n(&gw->last_buffer, gbuf, __ATOMIC_RELEASE);
}

extern "C" {
    ALWAYS_INLINE_ONLY bool gorilla_writer_write(gorilla_writer_t *gw, uint32_t number)
    {
        gorilla_header_t *hdr = &gw->last_buffer->header;
        uint32_t *data = gw->last_buffer->data;

        // this is the first number we are writing
        if (hdr->entries == 0) {
            if (hdr->nbits + bit_size<uint32_t>() >= gw->capacity)
                return false;
            bit_buffer_write(data, hdr->nbits, number, bit_size<uint32_t>());

            __atomic_fetch_add(&hdr->nbits, bit_size<uint32_t>(), __ATOMIC_RELEASE);
            __atomic_fetch_add(&hdr->entries, 1, __ATOMIC_RELEASE);
            gw->prev_number = number;
            return true;
        }

        // write true/false based on whether we got the same number or not.
        if (number == gw->prev_number) {
            if (hdr->nbits + 1 >= gw->capacity)
                return false;

            bit_buffer_write(data, hdr->nbits, static_cast<uint32_t>(1), 1);
            __atomic_fetch_add(&hdr->nbits, 1, __ATOMIC_RELEASE);
            __atomic_fetch_add(&hdr->entries, 1, __ATOMIC_RELEASE);
            return true;
        }

        if (hdr->nbits + 1 >= gw->capacity)
            return false;
        bit_buffer_write(data, hdr->nbits, static_cast<uint32_t>(0), 1);
        __atomic_fetch_add(&hdr->nbits, 1, __ATOMIC_RELEASE);

        uint32_t xor_value = gw->prev_number ^ number;
        uint32_t xor_lzc = (bit_size<uint32_t>() == 32) ? __builtin_clz(xor_value) : __builtin_clzll(xor_value);
        uint32_t is_xor_lzc_same = (xor_lzc == gw->prev_xor_lzc) ? 1 : 0;

        if (hdr->nbits + 1 >= gw->capacity)
            return false;
        bit_buffer_write(data, hdr->nbits, is_xor_lzc_same, 1);
        __atomic_fetch_add(&hdr->nbits, 1, __ATOMIC_RELEASE);

        if (!is_xor_lzc_same) {
            size_t bits_needed = (bit_size<uint32_t>() == 32) ? 5 : 6;
            if ((hdr->nbits + bits_needed) >= gw->capacity)
                return false;
            bit_buffer_write(data, hdr->nbits, xor_lzc, bits_needed);
            __atomic_fetch_add(&hdr->nbits, bits_needed, __ATOMIC_RELEASE);
        }

        // write the bits of the XOR'd value without the LZC prefix
        if (hdr->nbits + (bit_size<uint32_t>() - xor_lzc) >= gw->capacity)
            return false;
        bit_buffer_write(data, hdr->nbits, xor_value, bit_size<uint32_t>() - xor_lzc);
        __atomic_fetch_add(&hdr->nbits, bit_size<uint32_t>() - xor_lzc, __ATOMIC_RELEASE);
        __atomic_fetch_add(&hdr->entries, 1, __ATOMIC_RELEASE);

        gw->prev_number = number;
        gw->prev_xor_lzc = xor_lzc;
        return true;
    }
}

gorilla_buffer_t *gorilla_writer_drop_head_buffer(gorilla_writer_t *gw) {
    if (!gw->head_buffer)
        return NULL;

    gorilla_buffer_t *curr_head = gw->head_buffer;
    gorilla_buffer_t *next_head = gw->head_buffer->header.next;
    __atomic_store_n(&gw->head_buffer, next_head, __ATOMIC_RELEASE);
    return curr_head;
}

uint32_t gorilla_writer_actual_nbytes(const gorilla_writer_t *gw)
{
    uint32_t nbytes = 0;

    const gorilla_buffer_t *curr_gbuf = __atomic_load_n(&gw->head_buffer, __ATOMIC_ACQUIRE);
    do {
        const gorilla_buffer_t *next_gbuf = __atomic_load_n(&curr_gbuf->header.next, __ATOMIC_ACQUIRE);

        nbytes += RRDENG_GORILLA_32BIT_BUFFER_SIZE;

        curr_gbuf = next_gbuf;
    } while (curr_gbuf);

    return nbytes;
}

uint32_t gorilla_writer_optimal_nbytes(const gorilla_writer_t *gw)
{
    uint32_t nbytes = 0;

    const gorilla_buffer_t *curr_gbuf = __atomic_load_n(&gw->head_buffer, __ATOMIC_ACQUIRE);
    do {
        const gorilla_buffer_t *next_gbuf = __atomic_load_n(&curr_gbuf->header.next, __ATOMIC_ACQUIRE);

        if(next_gbuf)
            nbytes += RRDENG_GORILLA_32BIT_BUFFER_SIZE;
        else {
            // a buffer the writer has just linked may have no bits yet
            uint32_t nbits = __atomic_load_n(&curr_gbuf->header.nbits, __ATOMIC_ACQUIRE);
            if (nbits)
                nbytes += gorilla_buffer_nbytes(nbits);
        }

        curr_gbuf = next_gbuf;
    } while (curr_gbuf);

    return nbytes;
}

#ifdef NETDATA_INTERNAL_CHECKS
// -W unittest only: hooks that let the unittest act as the writer inside a window of a reader, a seek or the
// serializer
static void (*gorilla_reader_unittest_hook)(void) = nullptr;
static void (*gorilla_serialize_unittest_hook)(void) = nullptr;

static void gorilla_unittest_pause(void (**hookp)(void))
{
    void (*hook)(void) = __atomic_load_n(hookp, __ATOMIC_RELAXED);
    if (unlikely(hook))
        hook();
}
#endif

// Copies the chain into dst, one RRDENG_GORILLA_32BIT_BUFFER_SIZE block per buffer. At shutdown a collector may still
// be appending, so each copied header is a snapshot taken before the buffer's data is read: next first (a linked
// buffer is final), then entries (the bits of every counted value are published before it), then nbits. The copy
// holds every value its headers count; values appended after the snapshot are left out. If the chain has grown past
// dst_size since the page was sized, the copy ends at the last buffer that fits. dst may be unaligned.
// Returns false only when dst cannot hold a single buffer.
bool gorilla_writer_serialize(const gorilla_writer_t *gw, uint8_t *dst, uint32_t dst_size) {
    constexpr size_t header_bytes = sizeof(gorilla_header_t);
    constexpr size_t data_words = (RRDENG_GORILLA_32BIT_BUFFER_SIZE - header_bytes) / sizeof(uint32_t);
    static_assert(header_bytes + data_words * sizeof(uint32_t) == RRDENG_GORILLA_32BIT_BUFFER_SIZE,
                  "a gorilla buffer is its header and whole data words");

    if (dst_size < RRDENG_GORILLA_32BIT_BUFFER_SIZE)
        return false;

    const gorilla_buffer_t *curr_gbuf = __atomic_load_n(&gw->head_buffer, __ATOMIC_ACQUIRE);
    while (curr_gbuf) {
        gorilla_header_t hdr;
        hdr.next = __atomic_load_n(&curr_gbuf->header.next, __ATOMIC_ACQUIRE);
        hdr.entries = __atomic_load_n(&curr_gbuf->header.entries, __ATOMIC_ACQUIRE);
#ifdef NETDATA_INTERNAL_CHECKS
        // -W unittest: the writer appends here, so a copy that read nbits before entries would fail the tests
        gorilla_unittest_pause(&gorilla_serialize_unittest_hook);
#endif
        hdr.nbits = __atomic_load_n(&curr_gbuf->header.nbits, __ATOMIC_ACQUIRE);

        // the next buffer does not fit: this copy is the last one
        if (dst_size < 2 * RRDENG_GORILLA_32BIT_BUFFER_SIZE)
            hdr.next = NULL;

        memcpy(dst, &hdr, header_bytes);
        for (size_t i = 0; i < data_words; i++) {
            uint32_t word = gorilla_data_word_load(&curr_gbuf->data[i]);
            memcpy(dst + header_bytes + i * sizeof(word), &word, sizeof(word));
        }

        dst += RRDENG_GORILLA_32BIT_BUFFER_SIZE;
        dst_size -= RRDENG_GORILLA_32BIT_BUFFER_SIZE;
        curr_gbuf = hdr.next;
    }

    return true;
}

bool gorilla_buffer_patch(gorilla_buffer_t *gbuf, size_t nbuffers, uint32_t *entries) {
    gorilla_buffer_t *curr_gbuf = gbuf;
    uint32_t n = curr_gbuf->header.entries;
    size_t buffers = 1;

    if(unlikely(!gorilla_disk_buffer_has_valid_nbits(curr_gbuf)))
        return false;

    while (curr_gbuf->header.next) {
        if(unlikely(buffers == nbuffers))
            return false;

        auto *buf = static_cast<unsigned char *>(static_cast<void *>(curr_gbuf));
        auto *next_gbuf = static_cast<gorilla_buffer_t *>(static_cast<void *>(buf + RRDENG_GORILLA_32BIT_BUFFER_SIZE));

        assert(((uintptr_t) (next_gbuf) % sizeof(uintptr_t)) == 0 &&
               "Gorilla buffer not aligned to uintptr_t");

        curr_gbuf->header.next = next_gbuf;
        curr_gbuf = curr_gbuf->header.next;
        buffers++;

        if(unlikely(!gorilla_disk_buffer_has_valid_nbits(curr_gbuf)))
            return false;

        n += curr_gbuf->header.entries;
    }

    *entries = n;
    return true;
}

gorilla_reader_t gorilla_writer_get_reader(const gorilla_writer_t *gw)
{
    const gorilla_buffer_t *buffer = __atomic_load_n(&gw->head_buffer, __ATOMIC_ACQUIRE);

    uint32_t entries = __atomic_load_n(&buffer->header.entries, __ATOMIC_ACQUIRE);
    uint32_t capacity = __atomic_load_n(&buffer->header.nbits, __ATOMIC_ACQUIRE);

    return gorilla_reader_t {
        .buffer = buffer,
        .entries = entries,
        .index = 0,
        .capacity = capacity,
        .position = 0,
        .prev_number = 0,
        .prev_xor_lzc = 0,
        .prev_xor = 0,
    };
}

gorilla_reader_t gorilla_reader_init(const gorilla_buffer_t *gbuf)
{
    uint32_t entries = __atomic_load_n(&gbuf->header.entries, __ATOMIC_ACQUIRE);
    uint32_t capacity = __atomic_load_n(&gbuf->header.nbits, __ATOMIC_ACQUIRE);

    return gorilla_reader_t {
        .buffer = gbuf,
        .entries = entries,
        .index = 0,
        .capacity = capacity,
        .position = 0,
        .prev_number = 0,
        .prev_xor_lzc = 0,
        .prev_xor = 0,
    };
}

static bool gorilla_reader_read_bits(gorilla_reader_t *gr, const uint32_t *data, uint32_t *number, size_t nbits)
{
    if (unlikely(gr->position > gr->capacity || nbits > gr->capacity - gr->position))
        return false;

    bit_buffer_read(data, gr->position, number, nbits);
    gr->position += nbits;
    return true;
}

extern "C" {
    ALWAYS_INLINE_ONLY bool gorilla_reader_read(gorilla_reader_t *gr, uint32_t *number)
    {
        const uint32_t *data = gr->buffer->data;

        while (gr->index + 1 > gr->entries) {
            // We don't have any more entries to return. However, the writer
            // might have updated the buffer's entries. We need to check once
            // more in case more elements were added.
            gr->entries = __atomic_load_n(&gr->buffer->header.entries, __ATOMIC_ACQUIRE);
            gr->capacity = __atomic_load_n(&gr->buffer->header.nbits, __ATOMIC_ACQUIRE);

            // if the reader's current buffer has not been updated, we need to
            // check if it has a pointer to a next buffer.
            if (gr->index + 1 > gr->entries) {
#ifdef NETDATA_INTERNAL_CHECKS
                // -W unittest: the writer acts between the entries reload above and the load of next below
                gorilla_unittest_pause(&gorilla_reader_unittest_hook);
#endif
                gorilla_buffer_t *next_buffer = __atomic_load_n(&gr->buffer->header.next, __ATOMIC_ACQUIRE);

                if (!next_buffer)
                    return false;

                // The writer appends the last values of this buffer before it
                // links the next one, and they may have landed after the loads
                // above: read this buffer's entries again before leaving it.
                gr->entries = __atomic_load_n(&gr->buffer->header.entries, __ATOMIC_ACQUIRE);
                gr->capacity = __atomic_load_n(&gr->buffer->header.nbits, __ATOMIC_ACQUIRE);
                if (gr->index + 1 <= gr->entries)
                    break;

                *gr = gorilla_reader_init(next_buffer);
                data = gr->buffer->data;
            }
            else
                break;
        }

        // read the first number
        if (gr->index == 0) {
            if (unlikely(!gorilla_reader_read_bits(gr, data, number, bit_size<uint32_t>())))
                return false;
            gr->index++;
            gr->prev_number = *number;
            return true;
        }

        // process same-number bit
        uint32_t is_same_number;
        if (unlikely(!gorilla_reader_read_bits(gr, data, &is_same_number, 1)))
            return false;

        if (is_same_number) {
            *number = gr->prev_number;
            gr->index++;
            return true;
        }

        // proceess same-xor-lzc bit
        uint32_t xor_lzc = gr->prev_xor_lzc;

        uint32_t same_xor_lzc;
        if (unlikely(!gorilla_reader_read_bits(gr, data, &same_xor_lzc, 1)))
            return false;

        if (!same_xor_lzc) {
            size_t xor_lzc_bits = (bit_size<uint32_t>() == 32) ? 5 : 6;
            if (unlikely(!gorilla_reader_read_bits(gr, data, &xor_lzc, xor_lzc_bits)))
                return false;
        }

        // process the non-lzc suffix
        uint32_t xor_value = 0;
        if (unlikely(!gorilla_reader_read_bits(gr, data, &xor_value, bit_size<uint32_t>() - xor_lzc)))
            return false;

        *number = (gr->prev_number ^ xor_value);

        gr->index++;
        gr->prev_number = *number;
        gr->prev_xor_lzc = xor_lzc;
        gr->prev_xor = xor_value;

        return true;
    }
}

/*
 * Position a reader before value `position` (0-based) of the chain at `head`.
 *
 * Every buffer is encoded on its own: the writer resets its state when it adds a
 * buffer and the reader starts afresh on each one, so whole buffers are skipped by
 * their entries and only the values before `position` in the target buffer are
 * decoded. A buffer is skipped only when it has a next one, which makes its
 * entries final on a page that is still being written.
 *
 * Skipped buffers are not decoded, so their entries are trusted: on a disk buffer
 * whose entries claim more values than its bits hold, a sequential read stops at
 * the missing values, while a seek past that buffer returns the later values at
 * positions shifted by the difference. The writer never produces such a buffer.
 *
 * With `total`, the whole chain is walked, the sum of its entries is stored there
 * and `position` is clamped to it. Without it, the walk stops at the target
 * buffer and the caller must have clamped `position` to the page's entries.
 */
gorilla_reader_t gorilla_reader_seek(const gorilla_buffer_t *head, uint32_t position, uint32_t *total)
{
    const gorilla_buffer_t *target = head;
    const gorilla_buffer_t *next;
    uint32_t skipped = 0;
    uint32_t entries_sum = 0;

    for (const gorilla_buffer_t *buf = head; buf; buf = next) {
        // next before entries: the writer links the next buffer after the last
        // append to this one
        next = __atomic_load_n(&buf->header.next, __ATOMIC_ACQUIRE);
#ifdef NETDATA_INTERNAL_CHECKS
        gorilla_unittest_pause(&gorilla_reader_unittest_hook);
#endif
        uint32_t entries = __atomic_load_n(&buf->header.entries, __ATOMIC_ACQUIRE);
        entries_sum += entries;

        if (buf == target) {
            if (next && entries <= position - skipped) {
                skipped += entries;
                target = next;
            }
            else if (!total)
                break;
        }
    }

    if (total) {
        *total = entries_sum;
        if (position > entries_sum)
            position = entries_sum;
    }

    gorilla_reader_t gr = gorilla_reader_init(target);
    for (uint32_t i = skipped; i < position; i++) {
        uint32_t value;
        if (!gorilla_reader_read(&gr, &value))
            break; // the cursor returns empty points from here
    }

    return gr;
}

extern "C" {
struct aral;
void aral_unmark_allocation(struct aral *ar, void *ptr);
}

void gorilla_writer_aral_unmark(const gorilla_writer_t *gw, struct aral *ar)
{
    const gorilla_buffer_t *curr_gbuf = __atomic_load_n(&gw->head_buffer, __ATOMIC_ACQUIRE);
    while (curr_gbuf) {
        const gorilla_buffer_t *next_gbuf = __atomic_load_n(&curr_gbuf->header.next, __ATOMIC_ACQUIRE);

        aral_unmark_allocation(ar, const_cast<void*>(static_cast<const void*>(curr_gbuf)));

        curr_gbuf = next_gbuf;
    }
}

/*
 * -W unittest: a reader of a hot page must not skip the values the writer
 * appends to a buffer right before it links the next one, and a page copied
 * for flushing while the writer appends must still be a valid disk image.
 */

#include <algorithm>
#include <memory>
#include <new>
#include <utility>
#include <vector>

namespace {

struct gorilla_unittest_buffer_delete {
    void operator()(gorilla_buffer_t *p) const { ::operator delete(p); }
};

struct gorilla_unittest_hot_page {
    const size_t slots;

    // zeroed raw buffers, as the dbengine allocates them
    std::vector<std::unique_ptr<gorilla_buffer_t, gorilla_unittest_buffer_delete>> storage;
    std::vector<uint32_t> written;
    gorilla_writer_t gw{};
    uint32_t next_value = 1000;

    explicit gorilla_unittest_hot_page(size_t buffer_slots) : slots(buffer_slots) {
        gw = gorilla_writer_init(new_buffer(), slots);
    }

    gorilla_buffer_t *new_buffer() {
        size_t bytes = slots * sizeof(uint32_t);
        std::unique_ptr<gorilla_buffer_t, gorilla_unittest_buffer_delete> buf(
            static_cast<gorilla_buffer_t *>(::operator new(bytes)));
        std::memset(buf.get(), 0, bytes);
        storage.push_back(std::move(buf));
        return storage.back().get();
    }

    // as pgd_append_point() does: a full buffer makes the write fail, then link a new one
    void write_one() {
        uint32_t v = next_value;
        next_value = next_value * 2654435761u + 1;
        if (!gorilla_writer_write(&gw, v)) {
            gorilla_writer_add_buffer(&gw, new_buffer(), slots);
            gorilla_writer_write(&gw, v);
        }
        written.push_back(v);
    }

    // fill the current buffer and link the next one
    void write_until_new_buffer() {
        size_t buffers = storage.size();
        while (storage.size() == buffers)
            write_one();
    }

    // a chain of full buffers, ending in a buffer that holds a few values
    void fill(size_t full_buffers) {
        for (size_t i = 0; i < full_buffers; i++)
            write_until_new_buffer();
        write_one();
        write_one();
    }

    std::vector<uint32_t> first_written(size_t n) const {
        return std::vector<uint32_t>(written.begin(), written.begin() + (ptrdiff_t)n);
    }
};

gorilla_unittest_hot_page *gorilla_unittest_page = nullptr;

#ifdef NETDATA_INTERNAL_CHECKS
void gorilla_unittest_writer_in_window(void) {
    __atomic_store_n(&gorilla_reader_unittest_hook, (void (*)(void)) nullptr, __ATOMIC_RELAXED);
    gorilla_unittest_page->write_until_new_buffer();
}

// the serializer calls the hook once per buffer, between its entries and nbits loads, before the copy:
// act once, when it reaches the buffer that was the tail when the hook was armed
size_t gorilla_unittest_serialize_calls = 0;
size_t gorilla_unittest_serialize_act_at = 0;
bool gorilla_unittest_serialize_links = false;

void gorilla_unittest_serializer_in_window(void) {
    if (++gorilla_unittest_serialize_calls != gorilla_unittest_serialize_act_at)
        return;

    __atomic_store_n(&gorilla_serialize_unittest_hook, (void (*)(void)) nullptr, __ATOMIC_RELAXED);
    if (gorilla_unittest_serialize_links)
        gorilla_unittest_page->write_until_new_buffer();
    else
        gorilla_unittest_page->write_one();
}

void gorilla_unittest_arm_serializer(gorilla_unittest_hot_page *page, bool links) {
    gorilla_unittest_page = page;
    gorilla_unittest_serialize_calls = 0;
    gorilla_unittest_serialize_act_at = page->storage.size();
    gorilla_unittest_serialize_links = links;
    __atomic_store_n(&gorilla_serialize_unittest_hook, &gorilla_unittest_serializer_in_window, __ATOMIC_RELAXED);
}

void gorilla_unittest_disarm_serializer(void) {
    __atomic_store_n(&gorilla_serialize_unittest_hook, (void (*)(void)) nullptr, __ATOMIC_RELAXED);
    gorilla_unittest_page = nullptr;
}
#endif

// values with long runs and noisy stretches, as real metrics have
uint32_t gorilla_unittest_value(uint32_t i, uint32_t pattern)
{
    switch (pattern) {
        case 0: return 42;                                       // constant
        case 1: return (i * 2654435761u) ^ (i >> 3);             // noisy
        case 2: return (i / 37) % 2 ? (i * 2654435761u) : 7;     // runs and noise
        default: return 1000 + (i % 5);                          // small changes
    }
}

std::vector<uint32_t> gorilla_unittest_read_all(const gorilla_buffer_t *head)
{
    std::vector<uint32_t> values;
    gorilla_reader_t gr = gorilla_reader_init(head);
    uint32_t value;
    while (gorilla_reader_read(&gr, &value))
        values.push_back(value);
    return values;
}

// seeking to every position must give the same values as reading from the start
bool gorilla_unittest_seek_matches(const char *what, const gorilla_buffer_t *head,
                                   const std::vector<uint32_t> &all, bool with_total)
{
    uint32_t n = all.size();
    for (uint32_t position = 0; position <= n + 2; position++) {
        uint32_t total = 0;
        gorilla_reader_t gr = gorilla_reader_seek(head, with_total ? position : std::min(position, n),
                                                  with_total ? &total : nullptr);
        if (with_total && total != n) {
            fprintf(stderr, "gorilla: seek %s: position %u total %u, expected %u: FAILED\n", what, position, total, n);
            return false;
        }

        uint32_t value;
        for (uint32_t i = std::min(position, n); i < n; i++) {
            if (!gorilla_reader_read(&gr, &value) || value != all[i]) {
                fprintf(stderr, "gorilla: seek %s: position %u, value %u wrong: FAILED\n", what, position, i);
                return false;
            }
        }
        if (gorilla_reader_read(&gr, &value)) {
            fprintf(stderr, "gorilla: seek %s: position %u read past the end: FAILED\n", what, position);
            return false;
        }
    }
    return true;
}

bool gorilla_unittest_seek(void)
{
    bool ok = true;
    size_t pages = 0, buffers = 0;

    for (size_t slots : {size_t(8), size_t(RRDENG_GORILLA_32BIT_BUFFER_SLOTS)}) {
        for (uint32_t pattern = 0; pattern < 4; pattern++) {
            for (uint32_t count : {0u, 1u, 2u, 100u, 1024u}) {
                gorilla_unittest_hot_page page(slots);
                for (uint32_t i = 0; i < count; i++) {
                    uint32_t v = gorilla_unittest_value(i, pattern);
                    if (!gorilla_writer_write(&page.gw, v)) {
                        gorilla_writer_add_buffer(&page.gw, page.new_buffer(), slots);
                        gorilla_writer_write(&page.gw, v);
                    }
                }

                const gorilla_buffer_t *head = page.gw.head_buffer;
                std::vector<uint32_t> all = gorilla_unittest_read_all(head);
                if (all.size() != count) {
                    fprintf(stderr, "gorilla: seek: wrote %u values, read %zu: FAILED\n", count, all.size());
                    return false;
                }
                pages++;
                buffers += page.storage.size();

                // a page still being written, as pgdc_seek() reads it
                ok = ok && gorilla_unittest_seek_matches("hot page", head, all, true);

                // the same page as stored on disk: contiguous buffers, chain rebuilt
                size_t bytes = slots * sizeof(uint32_t);
                std::unique_ptr<gorilla_buffer_t, gorilla_unittest_buffer_delete> disk(
                    static_cast<gorilla_buffer_t *>(::operator new(page.storage.size() * bytes)));
                auto *disk_bytes = reinterpret_cast<uint8_t *>(disk.get());
                for (size_t b = 0; b < page.storage.size(); b++)
                    memcpy(disk_bytes + b * bytes, page.storage[b].get(), bytes);
                if (slots == RRDENG_GORILLA_32BIT_BUFFER_SLOTS) {
                    uint32_t entries = 0;
                    gorilla_buffer_t *disk_head = disk.get();
                    if (!gorilla_buffer_patch(disk_head, page.storage.size(), &entries) || entries != count) {
                        fprintf(stderr, "gorilla: seek: disk copy patch failed: FAILED\n");
                        return false;
                    }
                    ok = ok && gorilla_unittest_seek_matches("disk page", disk_head, all, false);
                }

                // a buffer linked by the writer but not written to yet
                gorilla_writer_add_buffer(&page.gw, page.new_buffer(), slots);
                ok = ok && gorilla_unittest_seek_matches("empty tail", head, all, true);

                // values appended after the seek are still read, as before
                if (count) {
                    uint32_t total = 0;
                    gorilla_reader_t gr = gorilla_reader_seek(head, count, &total);
                    gorilla_writer_write(&page.gw, 12345);
                    uint32_t value = 0;
                    if (total != count || !gorilla_reader_read(&gr, &value) || value != 12345) {
                        fprintf(stderr, "gorilla: seek: append after seek not read: FAILED\n");
                        ok = false;
                    }
                }

                if (!ok)
                    return false;
            }
        }
    }

    // a skipped buffer that claims more entries than it encodes: the values of the
    // next buffer are decoded from that buffer (the cursor is off by the extra count)
    {
        gorilla_unittest_hot_page page(8);
        page.write_until_new_buffer();
        page.write_one();
        page.write_one();

        gorilla_buffer_t *first = page.storage[0].get();
        uint32_t first_entries = first->header.entries;
        first->header.entries++;

        uint32_t total = 0, value = 0;
        gorilla_reader_t gr = gorilla_reader_seek(first, first_entries + 1, &total);
        if (total != page.written.size() + 1 || !gorilla_reader_read(&gr, &value) ||
            value != page.written[first_entries]) {
            fprintf(stderr, "gorilla: seek past a corrupt buffer: FAILED\n");
            return false;
        }
    }

    // the writer fills the buffer and links the next one while the seek walks it:
    // a buffer whose next was still NULL must not be skipped by a count read later
    {
        gorilla_unittest_hot_page page(8);
        gorilla_unittest_page = &page;
        page.write_one();

#ifdef NETDATA_INTERNAL_CHECKS
        __atomic_store_n(&gorilla_reader_unittest_hook, &gorilla_unittest_writer_in_window, __ATOMIC_RELAXED);
#else
        page.write_until_new_buffer();
#endif
        uint32_t total = 0, value = 0;
        gorilla_reader_t gr = gorilla_reader_seek(page.storage[0].get(), UINT32_MAX, &total);
#ifdef NETDATA_INTERNAL_CHECKS
        __atomic_store_n(&gorilla_reader_unittest_hook, (void (*)(void)) nullptr, __ATOMIC_RELAXED);
#endif
        gorilla_unittest_page = nullptr;

#ifdef NETDATA_INTERNAL_CHECKS
        // the walk saw no next, so it kept the buffer and counted only its entries;
        // the reader then moves on to the value appended to the next buffer
        bool walk_ok = total > 0 && total < page.written.size() &&
                       gorilla_reader_read(&gr, &value) && value == page.written[total];
#else
        bool walk_ok = total == page.written.size() && !gorilla_reader_read(&gr, &value);
#endif
        if (!walk_ok) {
            fprintf(stderr, "gorilla: seek while the writer links a buffer: total %u of %zu written: FAILED\n",
                    total, page.written.size());
            return false;
        }
    }

    fprintf(stderr, "gorilla: seek to every position of %zu pages (%zu buffers), hot and disk: OK\n", pages, buffers);
    return ok;
}

int gorilla_unittest_hot_reader(void)
{
    gorilla_unittest_hot_page page(8); // tiny buffers, so the writer links new ones often
    gorilla_unittest_page = &page;
    page.write_one();

    gorilla_reader_t gr = gorilla_writer_get_reader(&page.gw);
    std::vector<uint32_t> got;
    uint32_t value;

    for (int round = 0; round < 50; round++) {
        // drain what is there, so the next read reaches the end of the buffer
        while (gorilla_reader_read(&gr, &value))
            got.push_back(value);

#ifdef NETDATA_INTERNAL_CHECKS
        // the writer acts between the reader's entries reload and its next load
        __atomic_store_n(&gorilla_reader_unittest_hook, &gorilla_unittest_writer_in_window, __ATOMIC_RELAXED);
#else
        page.write_until_new_buffer();
#endif
    }
    while (gorilla_reader_read(&gr, &value))
        got.push_back(value);

#ifdef NETDATA_INTERNAL_CHECKS
    __atomic_store_n(&gorilla_reader_unittest_hook, (void (*)(void)) nullptr, __ATOMIC_RELAXED);
#endif
    gorilla_unittest_page = nullptr;

    size_t same = 0;
    while (same < got.size() && same < page.written.size() && got[same] == page.written[same])
        same++;

    bool ok = got.size() == page.written.size() && same == got.size();
    fprintf(stderr, "gorilla: hot page reader across %zu buffers: wrote %zu values, read %zu, first mismatch at %zu: %s\n",
            page.storage.size(), page.written.size(), got.size(), same, ok ? "OK" : "FAILED");

    return ok ? 0 : 1;
}

// serializes the page into dst_size bytes at a byte offset, then loads the image as pgd_create_from_disk_data()
// does: copy to aligned memory, patch the chain, read the values
int gorilla_unittest_serialize_check(const char *name, gorilla_unittest_hot_page &page, uint32_t dst_size,
                                     size_t offset, const std::vector<uint32_t> &expected)
{
    std::vector<uint64_t> raw((offset + dst_size) / sizeof(uint64_t) + 1, 0);
    uint8_t *dst = reinterpret_cast<uint8_t *>(raw.data()) + offset;
    bool serialized = gorilla_writer_serialize(&page.gw, dst, dst_size);

    std::vector<uint64_t> disk(dst_size / sizeof(uint64_t) + 1, 0);
    std::memcpy(disk.data(), dst, dst_size);
    auto *gbuf = reinterpret_cast<gorilla_buffer_t *>(disk.data());

    uint32_t entries = 0;
    bool patched = gorilla_buffer_patch(gbuf, dst_size / RRDENG_GORILLA_32BIT_BUFFER_SIZE, &entries);

    std::vector<uint32_t> got;
    if (patched) {
        gorilla_reader_t gr = gorilla_reader_init(gbuf);
        uint32_t value;
        while (got.size() <= expected.size() && gorilla_reader_read(&gr, &value))
            got.push_back(value);
    }

    bool ok = serialized && patched && entries == expected.size() && got == expected;
    fprintf(stderr, "gorilla: serialize %s: %s, %s, header entries %u, read %zu values, expected %zu: %s\n",
            name, serialized ? "copied" : "copy failed", patched ? "patched" : "patch rejected",
            entries, got.size(), expected.size(), ok ? "OK" : "FAILED");

    return ok ? 0 : 1;
}

int gorilla_unittest_serialize(void)
{
    constexpr size_t slots = RRDENG_GORILLA_32BIT_BUFFER_SLOTS;  // the serializer copies whole disk buffers
    constexpr uint32_t buffer_size = RRDENG_GORILLA_32BIT_BUFFER_SIZE;
    int errors = 0;

    {
        gorilla_unittest_hot_page page(slots);
        page.fill(3);
        errors += gorilla_unittest_serialize_check("whole chain", page, page.storage.size() * buffer_size, 0,
                                                   page.written);
        errors += gorilla_unittest_serialize_check("whole chain into an unaligned dst", page,
                                                   page.storage.size() * buffer_size, 3, page.written);

        // the chain grew since it was sized: the copy is the buffers that fit, ending at the last of them
        size_t fit = page.storage.size() - 1;
        size_t fit_entries = 0;
        for (size_t i = 0; i < fit; i++)
            fit_entries += page.storage[i]->header.entries;
        errors += gorilla_unittest_serialize_check("chain longer than dst", page, fit * buffer_size, 0,
                                                   page.first_written(fit_entries));
        errors += gorilla_unittest_serialize_check("chain longer than an unaligned dst", page, fit * buffer_size, 3,
                                                   page.first_written(fit_entries));

        // not even one buffer fits: nothing is written
        std::vector<uint8_t> small(buffer_size + 16, 0xA5);
        bool serialized = gorilla_writer_serialize(&page.gw, small.data() + 3, buffer_size - 1);
        bool untouched = true;
        for (uint8_t b : small)
            untouched = untouched && b == 0xA5;
        bool ok = !serialized && untouched;
        fprintf(stderr, "gorilla: serialize into a dst smaller than a buffer: %s, %s: %s\n",
                serialized ? "copied" : "refused", untouched ? "dst untouched" : "dst written", ok ? "OK" : "FAILED");
        errors += ok ? 0 : 1;
    }

#ifdef NETDATA_INTERNAL_CHECKS
    {
        // the writer appends one value to the tail between the serializer's entries and nbits loads:
        // the copy is the page as it was before the append
        gorilla_unittest_hot_page page(slots);
        page.fill(3);
        size_t buffers = page.storage.size();
        std::vector<uint32_t> before = page.written;

        gorilla_unittest_arm_serializer(&page, false);
        errors += gorilla_unittest_serialize_check("with a value appended during the copy", page, buffers * buffer_size,
                                                   3, before);
        gorilla_unittest_disarm_serializer();

        if (page.storage.size() != buffers || page.written.size() != before.size() + 1) {
            fprintf(stderr, "gorilla: serialize with a value appended during the copy: "
                            "the writer did not append in place: FAILED\n");
            errors++;
        }
    }

    {
        // the writer fills the tail and links a new buffer between the serializer's entries and nbits loads:
        // the copy must end at the old tail, as it was before the appends
        gorilla_unittest_hot_page page(slots);
        page.fill(3);
        size_t buffers = page.storage.size();
        std::vector<uint32_t> before = page.written;

        gorilla_unittest_arm_serializer(&page, true);
        errors += gorilla_unittest_serialize_check("with a buffer linked during the copy", page, buffers * buffer_size,
                                                   3, before);
        gorilla_unittest_disarm_serializer();

        if (page.storage.size() != buffers + 1) {
            fprintf(stderr, "gorilla: serialize with a buffer linked during the copy: "
                            "the writer did not link a buffer: FAILED\n");
            errors++;
        }
    }
#else
    fprintf(stderr, "gorilla: serialize with appends during the copy: skipped, needs NETDATA_INTERNAL_CHECKS\n");
#endif

    {
        // the flush statistics walk can see a buffer the writer has just linked and not written to yet
        gorilla_unittest_hot_page page(slots);
        page.fill(2);
        gorilla_writer_add_buffer(&page.gw, page.new_buffer(), slots);
        size_t buffers = page.storage.size();

        uint32_t optimal = gorilla_writer_optimal_nbytes(&page.gw);
        bool ok = optimal == (buffers - 1) * buffer_size;
        fprintf(stderr, "gorilla: optimal bytes with an empty tail buffer: %u, expected %zu: %s\n",
                optimal, (buffers - 1) * buffer_size, ok ? "OK" : "FAILED");
        errors += ok ? 0 : 1;

        errors += gorilla_unittest_serialize_check("with an empty tail buffer", page, buffers * buffer_size, 0,
                                                   page.written);
    }

    return errors ? 1 : 0;
}

} // namespace

extern "C" int gorilla_unittest(void)
{
    // both run, so one failing does not hide the other
    int errors = gorilla_unittest_seek() ? 0 : 1;
    errors += gorilla_unittest_hot_reader();
    errors += gorilla_unittest_serialize();
    return errors ? 1 : 0;
}

/*
 * Internal code used for fuzzing the library
*/

#ifdef ENABLE_FUZZER

#include <vector>

template<typename Word>
static std::vector<Word> random_vector(const uint8_t *data, size_t size) {
    std::vector<Word> V;

    V.reserve(1024);

    while (size >= sizeof(Word)) {
        size -= sizeof(Word);

        Word w;
        memcpy(&w, &data[size], sizeof(Word));
        V.push_back(w);
    }

    return V;
}

class Storage {
public:
    gorilla_buffer_t *alloc_buffer(size_t words) {
        uint32_t *new_buffer = new uint32_t[words]();
        assert(((((uintptr_t) new_buffer) % 8u) == 0) && "Unaligned buffer...");
        Buffers.push_back(new_buffer);
        return reinterpret_cast<gorilla_buffer_t *>(new_buffer);
    }

    void free_buffers() {
        for (uint32_t *buffer : Buffers) {
            delete[] buffer;
        }
    }
    
private:
    std::vector<uint32_t *> Buffers;
};

static void fuzz_disk_buffer_patch(const uint8_t *data, size_t size) {
    if (size == 0)
        return;

    const size_t buffer_size = RRDENG_GORILLA_32BIT_BUFFER_SIZE;
    if (size > SIZE_MAX - (buffer_size - 1))
        return;

    const size_t disk_size = ((size + buffer_size - 1) / buffer_size) * buffer_size;
    const size_t nbuffers = disk_size / buffer_size;
    const size_t words = disk_size / sizeof(uint32_t);

    Storage S;
    gorilla_buffer_t *disk_buffer = S.alloc_buffer(words);
    memcpy(disk_buffer, data, size);

    uint32_t entries = 0;
    if (gorilla_buffer_patch(disk_buffer, nbuffers, &entries)) {
        gorilla_reader_t gr = gorilla_reader_init(disk_buffer);

        // entries is fuzzer-controlled, so keep this path bounded.
        constexpr uint32_t max_reads = 16384;
        if (entries > max_reads)
            entries = max_reads;

        for (uint32_t i = 0; i != entries; i++) {
            uint32_t number = 0;
            if (!gorilla_reader_read(&gr, &number))
                break;
        }

        // seeking must stay bounded and in the chain, whatever the headers claim
        uint32_t position = (data[0] * 257u) % (entries + 1);
        gorilla_reader_t gs = gorilla_reader_seek(disk_buffer, position, nullptr);
        for (uint32_t i = position; i != entries; i++) {
            uint32_t number = 0;
            if (!gorilla_reader_read(&gs, &number))
                break;
        }
    }

    S.free_buffers();
}

extern "C" int LLVMFuzzerTestOneInput(const uint8_t *Data, size_t Size) {
    fuzz_disk_buffer_patch(Data, Size);

    if (Size < 4)
        return 0;

    std::vector<uint32_t> RandomData = random_vector<uint32_t>(Data, Size);

    Storage S;
    size_t words_per_buffer = 8;

    /*
     * write data
    */
    gorilla_buffer_t *first_buffer = S.alloc_buffer(words_per_buffer);
    gorilla_writer_t gw = gorilla_writer_init(first_buffer, words_per_buffer);

    for (size_t i = 0; i != RandomData.size(); i++) {
        bool ok = gorilla_writer_write(&gw, RandomData[i]);
        if (ok)
            continue;

        // add new buffer
        gorilla_buffer_t *buffer = S.alloc_buffer(words_per_buffer);
        gorilla_writer_add_buffer(&gw, buffer, words_per_buffer);

        ok = gorilla_writer_write(&gw, RandomData[i]);
        assert(ok && "Could not write data to new buffer!!!");
    }


    /*
     * read data
    */
    gorilla_reader_t gr = gorilla_writer_get_reader(&gw);

    for (size_t i = 0; i != RandomData.size(); i++) {
        uint32_t number = 0;
        bool ok = gorilla_reader_read(&gr, &number);
        assert(ok && "Failed to read number from gorilla buffer");

        assert((number == RandomData[i])
                && "Read wrong number from gorilla buffer");
    }

    /*
     * seek and read the rest
    */
    uint32_t position = RandomData[0] % (RandomData.size() + 1);
    uint32_t total = 0;
    gr = gorilla_reader_seek(gw.head_buffer, position, &total);
    assert(total == RandomData.size() && "Seek counted wrong entries");

    for (size_t i = position; i != RandomData.size(); i++) {
        uint32_t number = 0;
        bool ok = gorilla_reader_read(&gr, &number);
        assert(ok && number == RandomData[i] && "Read wrong number after seek");
    }

    S.free_buffers();
    return 0;
}

#endif /* ENABLE_FUZZER */

#ifdef ENABLE_BENCHMARK

#include <benchmark/benchmark.h>
#include <random>

static size_t NumItems = 1024;

static void BM_EncodeU32Numbers(benchmark::State& state) {
    std::random_device rd;
    std::mt19937 mt(rd());
    std::uniform_int_distribution<uint32_t> dist(0x0, 0x0000FFFF);

    std::vector<uint32_t> RandomData;
    for (size_t idx = 0; idx != NumItems; idx++) {
        RandomData.push_back(dist(mt));
    }
    std::vector<uint32_t> EncodedData(10 * RandomData.capacity(), 0);

    for (auto _ : state) {
        gorilla_writer_t gw = gorilla_writer_init(
            reinterpret_cast<gorilla_buffer_t *>(EncodedData.data()),
            EncodedData.size());

        for (size_t i = 0; i != RandomData.size(); i++)
            benchmark::DoNotOptimize(gorilla_writer_write(&gw, RandomData[i]));

        benchmark::ClobberMemory();
    }

    state.SetItemsProcessed(NumItems * state.iterations());
    state.SetBytesProcessed(NumItems * state.iterations() * sizeof(uint32_t));
}
BENCHMARK(BM_EncodeU32Numbers)->ThreadRange(1, 16)->UseRealTime();

static void BM_DecodeU32Numbers(benchmark::State& state) {
    std::random_device rd;
    std::mt19937 mt(rd());
    std::uniform_int_distribution<uint32_t> dist(0x0, 0xFFFFFFFF);

    std::vector<uint32_t> RandomData;
    for (size_t idx = 0; idx != NumItems; idx++) {
        RandomData.push_back(dist(mt));
    }
    std::vector<uint32_t> EncodedData(10 * RandomData.capacity(), 0);
    std::vector<uint32_t> DecodedData(10 * RandomData.capacity(), 0);

    gorilla_writer_t gw = gorilla_writer_init(
        reinterpret_cast<gorilla_buffer_t *>(EncodedData.data()),
        EncodedData.size());

    for (size_t i = 0; i != RandomData.size(); i++)
        gorilla_writer_write(&gw, RandomData[i]);

    for (auto _ : state) {
        gorilla_reader_t gr = gorilla_reader_init(reinterpret_cast<gorilla_buffer_t *>(EncodedData.data()));

        for (size_t i = 0; i != RandomData.size(); i++) {
            uint32_t number = 0;
            benchmark::DoNotOptimize(gorilla_reader_read(&gr, &number));
        }

        benchmark::ClobberMemory();
    }

    state.SetItemsProcessed(NumItems * state.iterations());
    state.SetBytesProcessed(NumItems * state.iterations() * sizeof(uint32_t));
}
BENCHMARK(BM_DecodeU32Numbers)->ThreadRange(1, 16)->UseRealTime();

#endif /* ENABLE_BENCHMARK */
