// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_MCP_HTTP_COMMON_H
#define NETDATA_MCP_HTTP_COMMON_H

#include "web/server/web_client.h"
#include "web/api/mcp_auth.h"

#include <stdbool.h>
#include <string.h>

static inline bool mcp_http_extract_api_key(struct web_client *w, char *buffer, size_t buffer_len)
{
    if (!w || !buffer || buffer_len == 0)
        return false;

    if (!w->url_query_string_decoded)
        return false;

    const char *query = buffer_tostring(w->url_query_string_decoded);
    if (!query || !*query)
        return false;

    if (*query == '?')
        query++;

    const char *api_key_str = strstr(query, "api_key=");
    if (!api_key_str)
        return false;

    api_key_str += strlen("api_key=");

    size_t i = 0;
    while (api_key_str[i] && api_key_str[i] != '&' && i < buffer_len - 1) {
        buffer[i] = api_key_str[i];
        i++;
    }

    buffer[i] = '\0';
    return i > 0;
}

static inline void mcp_http_disable_compression(struct web_client *w)
{
    if (!w)
        return;

    web_client_flag_clear(w, WEB_CLIENT_CHUNKED_TRANSFER);
    w->response.zoutput = false;
}

#ifdef NETDATA_MCP_DEV_PREVIEW_API_KEY
// Grant full access to a request that carries the MCP preview key, either already recognized for this client
// or as a valid api_key= in the query string. Returns true when access was granted.
static inline bool mcp_http_apply_api_key(struct web_client *w)
{
    if (web_client_has_mcp_preview_key(w)) {
        web_client_set_permissions(w, HTTP_ACCESS_ALL, HTTP_USER_ROLE_ADMIN, USER_AUTH_METHOD_GOD);
        return true;
    }

    char api_key_buffer[MCP_DEV_PREVIEW_API_KEY_LENGTH + 1];
    if (mcp_http_extract_api_key(w, api_key_buffer, sizeof(api_key_buffer)) &&
        mcp_api_key_verify(api_key_buffer, false)) {  // silent=false for MCP requests
        web_client_set_permissions(w, HTTP_ACCESS_ALL, HTTP_USER_ROLE_ADMIN, USER_AUTH_METHOD_GOD);
        return true;
    }

    return false;
}
#endif

#endif // NETDATA_MCP_HTTP_COMMON_H
