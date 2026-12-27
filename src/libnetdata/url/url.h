// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_URL_H
#define NETDATA_URL_H 1

#include "../libnetdata.h"

// ----------------------------------------------------------------------------
// URL encode / decode
// code from: http://www.geekhideout.com/urlcode.shtml

/* Converts a hex character to its integer value */
char from_hex(char ch);

/* Converts an integer value to its hex character*/
char to_hex(char code);

/* Returns a url-encoded version of str */
/* IMPORTANT: be sure to free() the returned string after use */
char *url_encode(const char *str);

char *url_decode_r(char *to, const char *url, size_t size);

bool url_is_request_complete_and_extract_payload(
    const char *begin, const char *end, size_t length, BUFFER **post_payload, size_t *expected_size);
char *url_find_protocol(char *s, const char *end);

// True when the header section of the request is complete and has a header called `name` (case-insensitive).
bool url_request_has_header(const char *request, const char *name);

#endif /* NETDATA_URL_H */
