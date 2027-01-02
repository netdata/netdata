// SPDX-License-Identifier: GPL-3.0-or-later

#include "mcp-tools-alert-transitions.h"
#include "mcp-tools.h"
#include "mcp-params.h"
#include "database/contexts/rrdcontext.h"

static const char *mcp_alert_transition_statuses[] = {
    "CRITICAL",
    "WARNING",
    "CLEAR",
    "UNDEFINED",
    "UNINITIALIZED",
    "REMOVED",
};

// Schema for alert transitions
void mcp_tool_list_alert_transitions_schema(BUFFER *buffer) {
    // Tool metadata
    buffer_json_member_add_object(buffer, "inputSchema");
    buffer_json_member_add_string(buffer, "type", "object");
    buffer_json_member_add_string(buffer, "title", "List alert transitions");
    
    buffer_json_member_add_object(buffer, "properties");
    
    // Time range
    mcp_schema_add_time_params(
        buffer,
        "alert transitions",
        false);

    mcp_schema_add_array_param(
        buffer, "alerts",
        "Filter by alert names",
        "Array of specific alert names to filter by. "
        "Each alert name must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_ALL_ALERTS "' to discover available alert names. "
        "If not specified, all alerts are included. "
        "Examples: [\"disk_space_usage\", \"cpu_iowait\", \"ram_in_use\"]",
        false);

    // Nodes filter
    mcp_schema_add_array_param(
        buffer, "nodes", "Filter nodes",
        "Show only alerts transitions for these nodes.\n"
        "Use '" MCP_TOOL_LIST_NODES "' to discover available nodes.\n"
        "If not specified, alerts transitions from all nodes are included. "
        "Examples: [\"node1\", \"node2\"], [\"web-server-01\", \"db-server-01\"]",
        false);
    
    mcp_schema_add_array_param(
        buffer, "metrics",
        "Filter by metrics",
        "Array of specific metric names to filter by. "
        "Each metric must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_METRICS "' to discover available metrics. "
        "If not specified, all metrics are included. "
        "Examples: [\"system.cpu\", \"system.load\"], [\"disk.io\", \"disk.space\"]",
        false);

    mcp_schema_add_array_param(
        buffer, "instances",
        "Filter by instances",
        "Query only the given instances.\n"
        "Use the '" MCP_TOOL_GET_METRICS_DETAILS "' tool to discover available instances for a metric.\n"
        "If no instances are specified, all instances of the metric are queried.\n"
        "Example: [\"instance1\", \"instance2\", \"instance3\"]\n."
        "IMPORTANT: when you have a choice, prefer to filter by labels instead of instances, because many monitored "
        "components may change instance names over time.",
        false);

    // Status filter (required multi-select enum)
    buffer_json_member_add_object(buffer, "status");
    {
        buffer_json_member_add_string(buffer, "type", "array");
        buffer_json_member_add_string(buffer, "title", "Filter by status");
        buffer_json_member_add_string(
            buffer, "description",
            "Select the alert statuses of interest. At least one status must be selected.\n"
            " - CRITICAL: the highest severity, indicates a critical issue that needs immediate attention.\n"
            " - WARNING: indicates a potential issue that should be monitored but is not critical.\n"
            " - CLEAR: the normal state state for alerts, indicating that the alert is not triggered.\n"
            " - UNDEFINED: the alerts failed to be evaluated (some variable of it is undefined, division by zero, etc).\n"
            " - UNINITIALIZED: the alert has not been initialized for the first time yet, no data available.\n"
            " - REMOVED: the alert was removed (happens during netdata shutdown, child disconnect, health reload).\n"
            "Multiple statuses can be selected. Example: [\"CRITICAL\", \"WARNING\"]");
        buffer_json_member_add_uint64(buffer, "minItems", 1);

        // Define items schema with enum values
        buffer_json_member_add_object(buffer, "items");
        {
            buffer_json_member_add_string(buffer, "type", "string");
            mcp_schema_add_enum(buffer, mcp_alert_transition_statuses, _countof(mcp_alert_transition_statuses));
        }
        buffer_json_object_close(buffer); // items
    }
    buffer_json_object_close(buffer); // status
    
    mcp_schema_add_array_param(
        buffer, "classifications",
        "Filter by classifications", 
        "Array of specific alert classifications to filter by. "
        "Each classification must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_ALL_ALERTS "' to discover available classifications. "
        "If not specified, all classifications are included. "
        "Examples: [\"Errors\", \"Latency\", \"Utilization\"]",
        false);
    
    mcp_schema_add_array_param(
        buffer, "types",
        "Filter by types",
        "Array of specific alert types to filter by. "
        "Each type must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_ALL_ALERTS "' to discover available types. "
        "If not specified, all types are included. "
        "Examples: [\"System\", \"Web Server\", \"Database\"]",
        false);
    
    mcp_schema_add_array_param(
        buffer, "components",
        "Filter by components",
        "Array of specific components to filter by. "
        "Each component must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_ALL_ALERTS "' to discover available components. "
        "If not specified, all components are included. "
        "Examples: [\"Network\", \"Disk\", \"Memory\"]",
        false);
    
    mcp_schema_add_array_param(
        buffer, "roles",
        "Filter by roles",
        "Array of specific roles to filter by. "
        "Each role must be an exact match - no wildcards or patterns allowed. "
        "Use '" MCP_TOOL_LIST_ALL_ALERTS "' to discover available roles. "
        "If not specified, all roles are included. "
        "Examples: [\"sysadmin\", \"webmaster\", \"dba\"]",
        false);
    
    // Cardinality limit
    mcp_schema_add_cardinality_limit(
        buffer,
        "Number of most recent alert transitions to return",
        MCP_ALERTS_CARDINALITY_LIMIT,  // default value
        1,  // minimum
        MAX(MCP_ALERTS_CARDINALITY_LIMIT, MCP_ALERTS_CARDINALITY_LIMIT_MAX));  // max value

    // Pagination cursor
    mcp_schema_add_string_param(buffer, "cursor",
        "Pagination cursor",
        "Pagination cursor from previous response. Use the 'nextCursor' value from the previous response to get the next page of results.",
        NULL, false);
    
    // Timeout parameter
    mcp_schema_add_timeout(buffer, "timeout",
        "Query timeout",
        "Maximum time to wait for the query to complete (in seconds)",
        60, 1, 3600, false);
    
    buffer_json_object_close(buffer); // properties
    
    // Required fields
    buffer_json_member_add_array(buffer, "required");
    buffer_json_add_array_item_string(buffer, "status");
    buffer_json_array_close(buffer);
    
    buffer_json_object_close(buffer); // inputSchema
}

// The transitions are matched with the statuses ignoring the case
static bool mcp_alert_transition_status_is_known(struct json_object *value) {
    const char *status = mcp_params_enum_string(value);
    for (size_t i = 0; status && i < _countof(mcp_alert_transition_statuses); i++) {
        if (strcasecmp(status, mcp_alert_transition_statuses[i]) == 0)
            return true;
    }

    return false;
}

// Execute alert transitions query
MCP_RETURN_CODE mcp_tool_list_alert_transitions_execute(MCP_CLIENT *mcpc, struct json_object *params, MCP_REQUEST_ID id __maybe_unused) {
    if (!mcpc)
        return MCP_RC_ERROR;
    
    // Extract nodes array
    CLEAN_BUFFER *nodes_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "nodes", false, false, MCP_TOOL_LIST_NODES, mcpc->error, &nodes_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract time parameters
    time_t after, before;
    if (!mcp_params_parse_time_window(params, &after, &before, 
                                      MCP_DEFAULT_AFTER_TIME, MCP_DEFAULT_BEFORE_TIME, 
                                      false, mcpc->error)) {
        return MCP_RC_INVALID_PARAMS;
    }
    
    // Extract cardinality limit
    size_t cardinality_limit = mcp_params_extract_size(
        params,
        "cardinality_limit",
        MCP_ALERTS_CARDINALITY_LIMIT,
        1,
        MAX(MCP_ALERTS_CARDINALITY_LIMIT, MCP_ALERTS_CARDINALITY_LIMIT_MAX),
        mcpc->error);
    if (buffer_strlen(mcpc->error) > 0) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract pagination cursor (global_id_anchor)
    usec_t global_id_anchor = 0;
    const char *cursor = mcp_params_extract_string(params, "cursor", NULL);
    if (cursor) {
        // Parse cursor as usec_t
        char *endptr;
        unsigned long long value = strtoull(cursor, &endptr, 10);
        if (*endptr != '\0' || endptr == cursor) {
            buffer_sprintf(mcpc->error, "Invalid cursor value");
            return MCP_RC_BAD_REQUEST;
        }
        global_id_anchor = (usec_t)value;
    }
    
    // Extract status array (required parameter)
    CLEAN_BUFFER *status_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "status", true, false, NULL, mcpc->error, &status_buffer)) {
        buffer_strcat(mcpc->error, " You must select at least one alert status to filter by.");
        return MCP_RC_BAD_REQUEST;
    }

    // the parse above proves 'status' is a non-empty array of strings
    struct json_object *status_obj = NULL;
    json_object_object_get_ex(params, "status", &status_obj);
    for (size_t i = 0; i < json_object_array_length(status_obj); i++) {
        if (!mcp_alert_transition_status_is_known(json_object_array_get_idx(status_obj, i))) {
            mcp_params_invalid_enum_error(
                mcpc->error, "status", mcp_alert_transition_statuses, _countof(mcp_alert_transition_statuses));
            return MCP_RC_INVALID_PARAMS;
        }
    }
    
    // Extract instances array
    CLEAN_BUFFER *instances_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "instances", false, false, NULL, mcpc->error, &instances_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract metrics array
    CLEAN_BUFFER *metrics_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "metrics", false, false, MCP_TOOL_LIST_METRICS, mcpc->error, &metrics_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract alerts array
    CLEAN_BUFFER *alerts_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "alerts", false, false, MCP_TOOL_LIST_ALL_ALERTS, mcpc->error, &alerts_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract classifications array
    CLEAN_BUFFER *classifications_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "classifications", false, false, MCP_TOOL_LIST_ALL_ALERTS, mcpc->error, &classifications_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract types array
    CLEAN_BUFFER *types_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "types", false, false, MCP_TOOL_LIST_ALL_ALERTS, mcpc->error, &types_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract components array
    CLEAN_BUFFER *components_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "components", false, false, MCP_TOOL_LIST_ALL_ALERTS, mcpc->error, &components_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract roles array
    CLEAN_BUFFER *roles_buffer = NULL;
    
    if (!mcp_params_parse_array_to_pattern(params, "roles", false, false, MCP_TOOL_LIST_ALL_ALERTS, mcpc->error, &roles_buffer)) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Extract timeout parameter
    int timeout = mcp_params_extract_timeout(params, "timeout", 60, 1, 3600, mcpc->error);
    if (buffer_strlen(mcpc->error) > 0) {
        return MCP_RC_BAD_REQUEST;
    }
    
    // Create request structure
    struct api_v2_contexts_request req = {
        .scope_nodes = buffer_tostring(nodes_buffer),
        .scope_contexts = NULL, // Not used for alert transitions
        .nodes = NULL,
        .contexts = NULL,
        .after = after,
        .before = before,
        .timeout_ms = timeout * 1000,  // Convert seconds to milliseconds
        .options = CONTEXTS_OPTION_CONFIGURATIONS | CONTEXTS_OPTION_MCP | CONTEXTS_OPTION_RFC3339 | CONTEXTS_OPTION_JSON_LONG_KEYS | CONTEXTS_OPTION_MINIFY,
        .cardinality_limit = cardinality_limit,
        .alerts = {
            .last = cardinality_limit,
            .global_id_anchor = global_id_anchor,
            .facets = {
                [ATF_STATUS] = buffer_tostring(status_buffer),
                [ATF_CLASS] = buffer_tostring(classifications_buffer),
                [ATF_TYPE] = buffer_tostring(types_buffer),
                [ATF_COMPONENT] = buffer_tostring(components_buffer),
                [ATF_ROLE] = buffer_tostring(roles_buffer),
                [ATF_NODE] = NULL,
                [ATF_ALERT_NAME] = buffer_tostring(alerts_buffer),
                [ATF_CHART_NAME] = buffer_tostring(instances_buffer),
                [ATF_CONTEXT] = buffer_tostring(metrics_buffer),
            },
        }
    };
    
    // Execute the query
    CONTEXTS_V2_MODE mode = CONTEXTS_V2_NODES | CONTEXTS_V2_ALERT_TRANSITIONS;
    CLEAN_BUFFER *t = buffer_create(0, NULL);
    int response = rrdcontext_to_json_v2(t, &req, mode);
    
    if (response != HTTP_RESP_OK) {
        buffer_sprintf(mcpc->error, "Query failed with response code %d", response);
        return MCP_RC_ERROR;
    }
    
    return mcp_tool_text_result(mcpc, id, t);
}
