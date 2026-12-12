// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_MCP_TOOLS_H
#define NETDATA_MCP_TOOLS_H

#include "mcp.h"

// Tools namespace method dispatcher (transport-agnostic)
MCP_RETURN_CODE mcp_tools_route(MCP_CLIENT *mcpc, const char *method, struct json_object *params, MCP_REQUEST_ID id);

// Complete a tool call successfully with a single text content item holding the text buffer
MCP_RETURN_CODE mcp_tool_text_result(MCP_CLIENT *mcpc, MCP_REQUEST_ID id, BUFFER *text);


#endif // NETDATA_MCP_TOOLS_H