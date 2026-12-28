// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_STRING_UTF8_H
#define NETDATA_STRING_UTF8_H 1

#include "../libnetdata.h"

#define IS_UTF8_BYTE(x) ((uint8_t)(x) & (uint8_t)0x80)
#define IS_UTF8_STARTBYTE(x) (IS_UTF8_BYTE(x) && ((uint8_t)(x) & (uint8_t)0x40))

#ifndef _countof
#define _countof(x) (sizeof(x) / sizeof(*(x)))
#endif

#if defined(OS_WINDOWS)

// any_to_utf16() and utf16_to_utf8() share one contract:
// - src_len counts source units (bytes for any_to_utf16(), UTF-16 code units for utf16_to_utf8());
//   -1 means src is NUL-terminated. src == NULL or src_len == 0 is an error.
// - dst == NULL or dst_size == 0 is a sizing call: returns the capacity needed, in destination units including
//   a terminating NUL, and sets *truncated (if given) to true. With an explicit src_len it always adds one unit
//   for the NUL, even if the input already ends with one.
// - Otherwise writes a NUL-terminated result, truncating to fit dst_size, and returns the units written
//   including the NUL. *truncated (if given) tells whether the result was cut.
// - Errors return 0, set *truncated (if given) to true, and leave dst empty when it has room.
// dst_size and the return value count wchar_t for UTF-16 and bytes for UTF-8. Truncation counts destination
// units, so it can split a UTF-8 sequence or a UTF-16 surrogate pair.
size_t any_to_utf16(uint32_t CodePage, wchar_t *dst, size_t dst_size, const char *src, int src_len, bool *truncated);

#define utf8_to_utf16(utf16, utf16_count, src, src_len) any_to_utf16(CP_UTF8, utf16, utf16_count, src, src_len, NULL)

size_t utf16_to_utf8(char *dst, size_t dst_size, const wchar_t *src, int src_len, bool *truncated);

// --------------------------------------------------------------------------------------------------------------------
// TXT_UTF8

typedef enum __attribute__((packed)) {
    TXT_SOURCE_UNKNOWN = 0,
    TXT_SOURCE_PROVIDER,
    TXT_SOURCE_FIELD_CACHE,
    TXT_SOURCE_EVENT_LOG,
    TXT_SOURCE_HARDCODED,

    // terminator
    TXT_SOURCE_MAX,
} TXT_SOURCE;

typedef struct {
    char *data;
    uint32_t size; // the allocated size of data buffer
    uint32_t used;  // the used size of the data buffer (including null terminators, if any)
    TXT_SOURCE src;
} TXT_UTF8;

void txt_utf8_append(TXT_UTF8 *dst, const char *txt, size_t txt_len);
void txt_utf8_set(TXT_UTF8 *dst, const char *txt, size_t txt_len);
void txt_utf8_empty(TXT_UTF8 *dst);
void txt_utf8_resize(TXT_UTF8 *dst, size_t required_size, bool keep);
void txt_utf8_cleanup(TXT_UTF8 *dst);

// --------------------------------------------------------------------------------------------------------------------
// TXT_UTF16

typedef struct {
    wchar_t *data;
    uint32_t size; // the allocated size of data buffer
    uint32_t used;  // the used size of the data buffer (including null terminators, if any)
} TXT_UTF16;

void txt_utf16_cleanup(TXT_UTF16 *dst);
void txt_utf16_resize(TXT_UTF16 *dst, size_t required_size, bool keep);
void txt_utf16_set(TXT_UTF16 *dst, const wchar_t *txt, size_t txt_len);
void txt_utf16_append(TXT_UTF16 *dst, const wchar_t *txt, size_t txt_len);

// --------------------------------------------------------------------------------------------------------------------

size_t txt_compute_new_size(size_t old_size, size_t required_size);

bool txt_utf16_to_utf8(TXT_UTF8 *utf8, TXT_UTF16 *utf16);
bool wchar_to_txt_utf8(TXT_UTF8 *dst, const wchar_t *src, int src_len);
char *utf16_to_utf8_strdupz(const wchar_t *src, size_t *dst_len);

// --------------------------------------------------------------------------------------------------------------------

#endif // OS_WINDOWS

#endif /* NETDATA_STRING_UTF8_H */
