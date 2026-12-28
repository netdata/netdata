# Netdata Functions: Developer Guide

> **Note**: This is the practical developer guide. For the complete technical specification, see [Functions v3 Protocol Reference](/src/plugins.d/FUNCTION_UI_REFERENCE.md). For topology Functions, use the dedicated [Topology Function Schema](/src/plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md).

## Overview

This guide teaches you how to create Netdata functions that provide interactive data through the web UI. You'll learn to build both simple tables and advanced log explorers.

**What You'll Learn:**
- How to create simple table functions for system monitoring
- How to build log explorer functions with faceted search
- All column types, options, and their UI effects
- Query patterns, filtering, and aggregation
- Real-world examples and best practices

**Quick Navigation:**
- [Part 1: Simple Table Functions](#part-1-simple-table-functions) - Basic monitoring data
- [Part 2: Log Explorer Functions](#part-2-log-explorer-functions) - Historical data with search
- [Part 3: Complete Options Reference](#part-3-complete-options-reference) - Every option explained
- [Topology Functions](/src/plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md) - Graph payloads, evidence rows, aggregation policy, and telemetry overlays

---

## Part 1: Simple Table Functions

Simple table functions display current system state - processes, connections, services, etc. They're perfect for "top-like" views and system monitoring.

**Implementation Architecture:**
- **Frontend handles**: Filtering, search, facet counting, sorting
- **Backend provides**: Raw data, column definitions, optional charts of the rows, an optional [time chart](#time-charts)
- **Performance**: Limited by browser processing (good for \<10k rows)
- **Query parameter**: Processed in frontend only (substring search)

## Your First Simple Table Function

Start with this minimal working example:

```json
{
  "status": 200,
  "type": "table",
  "has_history": false,
  "help": "Shows system services",
  "data": [
    ["nginx", 25, "Running"],
    ["mysql", 67, "Stopped"], 
    ["redis", 91, "Running"]
  ],
  "columns": {
    "name": {
      "index": 0,
      "name": "Service",
      "type": "string",
      "unique_key": true
    },
    "cpu": {
      "index": 1, 
      "name": "CPU %",
      "type": "bar-with-integer",
      "max": 100
    },
    "status": {
      "index": 2,
      "name": "Status",
      "type": "string"
    }
  }
}
```

This creates a basic 3-column table showing service names, CPU usage bars, and status.

## Essential Features for Simple Tables

### 1. Required Fields

Every simple table function needs:

```json
{
  "status": 200,           // HTTP status (200 = success)
  "type": "table",         // Always "table"
  "has_history": false,    // Simple table (not log explorer)
  "columns": {...},        // Column definitions
  "data": [...]           // Your actual data
}
```

### 2. Column Definitions

Each column must have:

```json
"column_id": {
  "index": 0,              // Position in data arrays (0-based)
  "name": "Display Name",  // Column header shown to users
  "type": "string"         // How to render the data
}
```

### 3. The Data Array

Data is an array of arrays - each inner array is one row:

```json
"data": [
  ["nginx", 25, "Running"],     // Row 1: index 0=name, 1=cpu, 2=status
  ["mysql", 67, "Stopped"],     // Row 2
  ["redis", 91, "Running"]      // Row 3
]
```

**Important**: Values must be in the same order as column `index` fields.

## Adding Visual Polish

Make your table more useful with these enhancements:

```json
{
  "status": 200,
  "type": "table",
  "has_history": false,
  "help": "System services with CPU usage and status",
  "data": [
    ["nginx", 25, "Running", {"severity": "normal"}],
    ["mysql", 67, "Stopped", {"severity": "critical"}],
    ["redis", 91, "Running", {"severity": "warning"}]
  ],
  "columns": {
    "name": {
      "index": 0,
      "name": "Service Name", 
      "type": "string",
      "unique_key": true,
      "sticky": true,
      "filter": "multiselect"
    },
    "cpu": {
      "index": 1,
      "name": "CPU Usage",
      "type": "bar-with-integer",
      "units": "%",
      "max": 100,
      "sort": "descending",
      "filter": "range"
    },
    "status": {
      "index": 2,
      "name": "Status", 
      "type": "string",
      "visualization": "pill",
      "filter": "multiselect"
    },
    "rowOptions": {"index": 3, "name": "Row styling", "type": "none", "visualization": "rowOptions", "visible": false}
  },
  "default_sort_column": "cpu"
}
```

**New Features Added:**
- **Row coloring**: `rowOptions` with severity levels
- **Sticky columns**: Pin important columns when scrolling
- **Filters**: Let users filter by categories or numeric ranges
- **Progress bars**: Visual CPU usage display
- **Pills**: Status badges with colors
- **Default sorting**: Start sorted by CPU usage

## Limitations of Simple Tables

Simple tables have certain limitations due to their frontend-only processing architecture:

- **No time axis in charts of the rows**: The frontend cannot tell when the values of a row happened. A
  [time chart](#time-charts) needs values that the backend computed for each part of the timeframe
- **Performance limits**: Frontend processing is limited by browser memory (recommend \<10k rows)  
- **No backend search**: Query parameter is not sent to backend - search happens client-side only
- **Static facet counts**: Counts are computed by frontend from all received data

For large datasets or advanced log analysis features, consider using log explorers (`has_history: true`).

## Advanced Simple Table Features

### Aggregated Views

Some functions can show both detailed and aggregated data. When enabled, facet pills show both counts:

```json
{
  "aggregated_view": {
    "column": "Count",
    "results_label": "unique combinations", 
    "aggregated_label": "connections"
  }
}
```

This enables smart facet pills like `"15 ⊃ 42"` meaning "15 connections aggregated into 42 rows".

### Charts Integration

Simple tables support interactive charts computed from your table data. The backend defines available charts, and the frontend computes and renders them.

**Chart Types Available:**
- `"bar"` - Basic bar chart
- `"stacked-bar"` - Multi-column stacked bars (most common)
- `"doughnut"` - Pie/doughnut chart  
- `"value"` - Simple numeric display

**Example Configuration:**
```json
{
  "charts": {
    "cpu_usage": {
      "name": "CPU Usage by Service",
      "type": "stacked-bar",
      "columns": ["user_cpu", "system_cpu", "guest_cpu"],
      "groupBy": "column",
      "aggregation": "sum"
    },
    "memory_breakdown": {
      "name": "Memory Types",
      "type": "doughnut", 
      "columns": ["resident", "virtual", "shared"],
      "groupBy": "all",
      "aggregation": "sum"
    }
  },
  "default_charts": [
    ["cpu_usage", "status"],
    ["memory_breakdown", "status"]
  ]
}
```

**Chart Options:**
- **`groupBy`**: 
  - `"column"` (default): Group by selected filter column
  - `"all"`: Aggregate all data together
- **`aggregation`**: `sum`, `mean`, `max`, `min`, `count`

**How It Works:**
1. Frontend takes your table data
2. Groups by selected column (e.g., "service type") 
3. Aggregates values using specified method (e.g., sum CPU values)
4. Renders chart with one bar/slice per group

### Time Charts

A table data response may carry one chart over time in `histogram`, the member that log explorers use for theirs. The
backend computes every bar, so the chart can show what the rows cannot, such as when each query of the table ran.
The chart is optional. Dashboards that do not draw it for tables show only the table.

Use it for series that change with every request, such as the biggest queries of a timeframe. Values that a metric can
hold belong in a metric: it has retention, alerts and dashboards.

```json
"histogram": {
  "id": "query",
  "name": "Query",
  "chart": {
    "db": {"update_every": 60},
    "view": {
      "title": "Active sessions by query",
      "after": 1697644200,
      "before": 1697644320,
      "update_every": 60,
      "units": "sessions",
      "chart_type": "stackedBar",
      "dimensions": {
        "grouped_by": ["dimension"],
        "ids": ["0x1A", "0x2B"],
        "names": ["SELECT ...", "UPDATE ..."],
        "units": ["sessions", "sessions"],
        "priorities": [0, 1]
      }
    },
    "result": {
      "labels": ["time", "0x1A", "0x2B"],
      "point": {"value": 0, "arp": 1, "pa": 2},
      "data": [
        [1697644200000, [2.5, 0, 0], [0, 0, 0]],
        [1697644260000, [null, 0, 1], [null, 0, 1]]
      ]
    }
  }
}
```

- `id` and `name` tell what the series are, such as the selected grouping.
- `view.after` is the start of the first bar, `view.before` the end of the last one, and `view.update_every` the width
  of a bar, all in seconds. Keep `title` the same for every timeframe: the dashboard can keep the first one it got.
- `view.dimensions` lists the series in stacking order. `ids` must be unique, `names` may repeat. Send `grouped_by`
  with one entry: without it, the dashboard splits IDs at commas.
- `result.data` has one row for every bar, also for bars without data: the start of the bar in **milliseconds**, then
  one array for each series. `point` tells the positions in this array: the value, the anomaly rate (0) and the
  annotations.
- **No data is not 0**: for time that was not measured, send `null` as the value and 1 (empty) as the annotation. The
  dashboard then leaves the bar empty.
- Info responses never carry the chart. Go structured responses set `FunctionResponse.TimeChart`: the framework writes
  this format and answers an invalid chart with 500, such as one with a repeated ID or with a value missing for a bar.

### Table Row Grouping

Simple tables support grouping rows with customizable aggregation. When users group by a column, rows with the same value are combined using the aggregation method you specify.

**Enable Grouping Options:**
```json
{
  "group_by": {
    "aggregated": [{
      "id": "by_status",
      "name": "By Status",
      "column": "status"
    }, {
      "id": "by_user", 
      "name": "By User",
      "column": "user"
    }]
  }
}
```

**Define Column Aggregation:**
Each column needs a summary type to control how values are aggregated when grouping:

```c
// In your C backend code
buffer_rrdf_table_add_field(
    wb, field_id++, "cpu_percent", "CPU %",
    RRDF_FIELD_TYPE_BAR_WITH_INTEGER,
    RRDF_FIELD_VISUAL_BAR,
    RRDF_FIELD_TRANSFORM_NUMBER,
    2, "%", 100.0, RRDF_FIELD_SORT_DESCENDING, NULL,
    RRDF_FIELD_SUMMARY_SUM,      // Sum CPU values when grouping
    RRDF_FIELD_FILTER_RANGE,
    RRDF_FIELD_OPTS_VISIBLE, NULL
);

buffer_rrdf_table_add_field(
    wb, field_id++, "process_count", "Processes", 
    RRDF_FIELD_TYPE_INTEGER,
    RRDF_FIELD_VISUAL_VALUE,
    RRDF_FIELD_TRANSFORM_NUMBER,
    0, "processes", NAN, RRDF_FIELD_SORT_DESCENDING, NULL,
    RRDF_FIELD_SUMMARY_COUNT,    // Count processes when grouping
    RRDF_FIELD_FILTER_RANGE,
    RRDF_FIELD_OPTS_VISIBLE, NULL
);
```

**Available Summary/Aggregation Types:**
- `RRDF_FIELD_SUMMARY_COUNT` - Count rows in group
- `RRDF_FIELD_SUMMARY_SUM` - Sum numeric values  
- `RRDF_FIELD_SUMMARY_MEAN` - Average values
- `RRDF_FIELD_SUMMARY_MIN` - Minimum value
- `RRDF_FIELD_SUMMARY_MAX` - Maximum value
- `RRDF_FIELD_SUMMARY_UNIQUECOUNT` - Count unique values
- `RRDF_FIELD_SUMMARY_MEDIAN` - Median value

**Example Result:**
When user groups by "service type", rows like:
```
nginx_worker1  25%  Running
nginx_worker2  30%  Running  
mysql_main     45%  Running
```

Become:
```
nginx    55%  2 processes  (25% + 30% CPU, 2 processes counted)
mysql    45%  1 process    (45% CPU, 1 process counted)
```

---

## Part 2: Log Explorer Functions

Log explorer functions (`has_history: true`) provide advanced log analysis with full-text search, faceted filtering, time navigation, and histograms. Perfect for systemd journals, event logs, and audit trails.

**Implementation Architecture:**
- **Backend handles**: Query processing, pattern matching, facet counting, filtering
- **Frontend provides**: UI for facets, histogram display, infinite scroll
- **Performance**: Scales to millions of records with sampling and server-side filtering  
- **Query parameter**: Processed by backend using Netdata simple patterns
- **Histograms**: Optional, generated by backend in Netdata chart format
- **Uses facets library**: All processing leverages `libnetdata/facets/`

### Complete Log Explorer Example

```json
{
  "status": 200,
  "type": "table", 
  "has_history": true,
  "help": "System journal with real-time updates",
  "accepted_params": [
    "info", "after", "before", "direction", "last", "anchor",
    "query", "facets", "histogram", "if_modified_since", 
    "data_only", "delta", "tail", "sampling"
  ],
  "table": {"id": "journal", "has_history": true},
  "columns": {
    "timestamp": {
      "index": 0,
      "name": "Time",
      "type": "timestamp",
      "transform": "datetime_usec",
      "sort": "descending|fixed",
      "sticky": true
    },
    "priority": {
      "index": 1, 
      "name": "Level",
      "type": "string",
      "visualization": "pill",
      "filter": "facet",
      "options": ["facet", "visible", "sticky"]
    },
    "message": {
      "index": 2,
      "name": "Message", 
      "type": "string",
      "full_width": true,
      "options": ["full_width", "wrap", "visible", "main_text", "fts"]
    },
    "rowOptions": {"index": 3, "name": "Row styling", "type": "none", "visualization": "rowOptions", "visible": false}
  },
  "data": [
    [1697644320000000, "ERROR", "Service failed", {"severity": "critical"}],
    [1697644319000000, "INFO", "Service started", {"severity": "normal"}]
  ],
  "facets": [
    {
      "id": "priority",
      "name": "Log Level",
      "order": 1,
      "options": [
        {"id": "ERROR", "name": "ERROR", "count": 45, "order": 1},
        {"id": "INFO", "name": "INFO", "count": 234, "order": 3}
      ]
    }
  ],
  "items": {
    "evaluated": 50000,
    "matched": 2520, 
    "returned": 100,
    "max_to_return": 100
  },
  "anchor": {
    "last_modified": 1697644320000000,
    "direction": "backward"
  }
}
```

**Key Features Demonstrated:**
- `has_history: true` - Enables log explorer UI with infinite scroll
- `accepted_params` - Full parameter support for advanced features
- **Faceted search** - Real-time counts computed by backend
- **Anchor pagination** - Efficient navigation through large datasets
- **Microsecond timestamps** - High precision for log entries
- **Full-text search** - Backend pattern matching with `"fts"` fields
- **Row coloring** - Severity-based visual indicators

## Essential Log Explorer Features

### 1. Faceted Search Sidebar

Facets provide dynamic filtering with real-time counts computed by the backend:

```json
{
  "facets": [
    {
      "id": "level",
      "name": "Log Level",
      "order": 1,
      "options": [
        {"id": "ERROR", "name": "ERROR", "count": 45, "order": 1},
        {"id": "WARN", "name": "WARN", "count": 123, "order": 2},
        {"id": "INFO", "name": "INFO", "count": 2341, "order": 3}
      ]
    }
  ]
}
```

**Important**: These counts are calculated by the backend facets library during query execution, not by the frontend. The backend scans through matching records and maintains counters for each facet value.

### 2. Full-Text Search

Enable powerful query search across all fields (processed by backend):

```json
{
  "columns": {
    "message": {
      "options": ["fts"],  // Make field full-text searchable
      // ... other options
    }
  }
}
```

**Important**: Unlike simple tables, the query parameter is sent to the backend and processed server-side using the facets library. The backend performs pattern matching and only returns matching records.

**Query Patterns** (using Netdata simple patterns):
- `"error"` - Find "error" anywhere (substring match)
- `"error|warning"` - Find "error" OR "warning" (pipe separator)
- `"!debug"` - Exclude logs containing "debug"
- `"!*debugging*|*debug*"` - Include "debug" but exclude "debugging"
- `"connection failed"` - Find exact phrase (spaces are literal)

**Pattern Evaluation Rules:**
1. **Within field**: Left-to-right, first match wins
2. **Across fields**: ALL fields evaluated, ANY negative match excludes row
3. **Case-insensitive** matching throughout

### 3. Time-Based Histograms

Visualize log distribution over time:

```json
{
  "available_histograms": [
    {"id": "level", "name": "Log Level", "order": 1},
    {"id": "source", "name": "Source", "order": 2}
  ],
  "histogram": {
    "id": "level",
    "name": "Log Level",
    "chart": {
      "view": {
        "title": "Events Distribution by Log Level",
        "after": 1697644200,
        "before": 1697644320,
        "update_every": 60,
        "units": "events",
        "chart_type": "stackedBar",
        "dimensions": {
          "grouped_by": ["dimension"],
          "ids": ["ERROR", "WARN", "INFO"],
          "names": ["ERROR", "WARN", "INFO"],
          "units": ["events", "events", "events"]
        }
      },
      "result": {
        "labels": ["time", "ERROR", "WARN", "INFO"],
        "point": {"value": 0, "arp": 1, "pa": 2},
        "data": [
          [1697644200000, [5, 0, 0], [12, 0, 0], [234, 0, 0]],
          [1697644260000, [3, 0, 0], [8, 0, 0], [198, 0, 0]]
        ]
      }
    }
  }
}
```

Histograms are optional and use the same format as Netdata's `/api/v3/data` endpoint. The backend generates histogram
data using the facets library. Other tables can send a chart in the same format, with a selector of their own to switch
it: see [Time Charts](#time-charts).

### 4. Anchor-Based Navigation

Handle large datasets with efficient pagination:

```json
{
  "items": {
    "evaluated": 50000,      // Total scanned
    "matched": 2520,         // Match filters
    "returned": 100,         // In this response
    "max_to_return": 100
  },
  "anchor": {
    "last_modified": 1697644320000000,
    "direction": "backward"
  }
}
```

### Parameter Integration Patterns

**Basic Monitoring Function:**
```json
{
  "accepted_params": ["info", "after", "before"]
}
```

**Advanced Log Function:**
```json
{
  "accepted_params": [
    "info", "after", "before", "direction", "last", "anchor",
    "query", "facets", "histogram", "if_modified_since",
    "data_only", "delta", "tail", "sampling", "slice"
  ]
}
```

**UI Feature Enablement:**
- `"slice"` → Enables "Full data queries" toggle
- `"direction"` → Enables bidirectional pagination
- `"tail"` → Enables streaming mode
- `"delta"` → Enables incremental updates
- `"query"` → Enables full-text search

## Advanced Log Explorer Features

### Column Options for Logs

Log explorers support special column options:

| Option | Effect |
|--------|--------|
| `"fts"` | Full-text searchable by query |
| `"facet"` | Appears in sidebar filters with counts |
| `"main_text"` | Primary content (usually message) |
| `"rich_text"` | May contain formatting |
| `"hidden"` | Hide by default |

Example:
```json
{
  "message": {
    "type": "string",
    "full_width": true,
    "options": ["full_width", "wrap", "visible", "main_text", "fts", "rich_text"]
  }
}
```

### Log-Specific UI Behavior

When `has_history: true`:
- **Sidebar**: Shows faceted filters instead of simple filters
- **Search box**: Queries all `fts` fields using pattern matching
- **Infinite scroll**: Loads more data as you scroll
- **Time navigation**: Jump to specific time periods
- **Sampling**: For very large datasets

---

## Part 3: Complete Options Reference

This section documents every field type, option, and behavior for quick reference while developing.

## Field Types and UI Rendering

### Text and Categories

```json
{
  "type": "string",
  "visualization": "value"    // Default: plain text, left-aligned
}
```

```json
{
  "type": "string", 
  "visualization": "pill"     // Colored badges for status/categories
}
```

```json
{
  "type": "string",
  "value_options": {
    "transform": "sql"        // SQL text: the dashboard highlights its syntax
  }
}
```

Declare `sql` only on columns that hold SQL text, whole or cut off at a length limit. Send the text as the database
reports it: the dashboard colors it without changing it, and filtering, grouping and copying use the sent text.
Dashboards that do not know the transform show plain text.

### Numbers and Metrics

```json
{
  "type": "integer",          // Right-aligned numbers
  "transform": "number",      // Respect decimal_points
  "decimal_points": 2
}
```

```json
{
  "type": "bar-with-integer", // Progress bars with values
  "max": 100,                 // Value that fills the bar; omit it to use the highest returned value
  "units": "%"
}
```

### Timestamp Format Requirements

**Simple Tables**: Use milliseconds with `datetime` transform
```json
{
  "type": "timestamp",
  "transform": "datetime",     // Expects milliseconds
  "data": [1697644320000]     // JavaScript Date format
}
```

**Log Explorers**: Use microseconds with `datetime_usec` transform  
```json
{
  "type": "timestamp", 
  "transform": "datetime_usec", // Expects microseconds
  "data": [1697644320000000]    // Microsecond precision
}
```

**Frontend Conversion:**
```javascript
// datetime_usec automatically converts to milliseconds
if (usec) {
  epoch = epoch ? Math.floor(epoch / 1000) : epoch
}
```

**API Parameters**: `after` and `before` are automatically converted from milliseconds to seconds when sent to functions.

```json
{
  "type": "duration",
  "transform": "duration_s"    // Formats seconds as "1d 2h 3m"
}
```

### Rich Content

```json
{
  "type": "feedTemplate",     // Full-width rich content
  "full_width": true          // Automatically applied
}
```

## Essential Column Options

### Layout Control

The dashboard uses column keys as headings by default. To display the column `name` instead, set
`show_ids` to `false` at the response root. Keep the keys stable for consumers such as
`default_sort_column`. Read each cell using the column's `index`, even when the column is hidden.
Use `visible` for the initial view. Saved column settings can override it, and row details can
show hidden diagnostics.

```json
{
  "unique_key": true,         // Row identifier (exactly one required)
  "sticky": true,             // Pin when scrolling horizontally
  "visible": true,            // Show by default
  "full_width": true,         // Expand to fill available space
  "wrap": true                // Enable text wrapping
}
```

### Filtering Options

```json
{
  "filter": "multiselect"     // Checkboxes (default for simple tables)
}
```

```json
{
  "filter": "range"           // Min/max sliders for numbers
}
```

```json
{
  "filter": "facet"           // Sidebar with counts (log explorers only)
}
```

### Sorting Options

```json
{
  "sort": "descending",       // Default sort direction
  "sortable": true            // Allow user sorting (default)
}
```

```json
{
  "sort": "descending|fixed", // Prevent user from changing sort
  "sortable": false
}
```

## Row-Level Features

### Row Coloring by Severity

Declare the hidden column under the exact key `rowOptions`, with `type: "none"` and
`visualization: "rowOptions"`. Put a plain object such as `{"severity": "critical"}` at that column's index
in every data row. A different column key or an extra `rowOptions` wrapper prevents the UI from finding the
styling. This example places it at index 2:

```json
{
  "columns": {
    "label": {"index": 0, "name": "Label", "type": "string"},
    "value": {"index": 1, "name": "Value", "type": "string"},
    "rowOptions": {"index": 2, "name": "Row styling", "type": "none", "visualization": "rowOptions", "visible": false}
  },
  "data": [
    ["normal data", "values", {"severity": "normal"}],
    ["warning data", "values", {"severity": "warning"}],
    ["error data", "values", {"severity": "critical"}],
    ["notice data", "values", {"severity": "notice"}]
  ]
}
```

**Severity Levels:**
- `"normal"` - Default text
- `"warning"` - Emphasized warning text
- `"critical"` - Emphasized error text
- `"notice"` - Emphasized text
- `"debug"` - Emphasized muted text

The cell renderer supports `critical`; `error` is not a styling severity. Source health strings and table
styling are separate contracts.

### Historical Charts for a Row

Set `row_charts` at the root of a table data response to offer **View charts** in row details.
The dashboard opens historical charts on the node that supplied the row. Each displayed series
is filtered by one exact chart label. The existing time window and drawer controls apply.

```json
"row_charts": {
  "label": "jvm_id",
  "column": "ID",
  "contexts_column": "ChartContexts",
  "title_column": "Workload"
}
```

- `label` names a chart label exactly as published. `column` identifies the cell containing its
  string value. Choose a stable label that uniquely identifies the history on this node.
- `contexts_column` names an array column. Supply the published contexts in display order,
  for example `["jvm.heap_used", "jvm.platform_threads"]`. A dummy column keeps these IDs out
  of the table and details. Use null when the row has no history.
- `title_column` optionally supplies the display name. The drawer uses the label value as a
  fallback. Use only values suitable for dashboard URLs in both title and filter fields.
- The label key, value and context IDs must each contain 1–128 ASCII letters, digits, dots,
  underscores or hyphens. The dashboard accepts 1–16 distinct contexts. If the node, filter or
  context list is missing or invalid, the action is unavailable. Never widen a missing filter.
- Use response column keys, as for `row_links`. Keep the declaration on full data responses.
  Data-only updates reuse it. Older dashboards ignore the declaration.

### Row Links and Comparisons

A table data response, Log Explorer format included, may declare two other row-level actions. Both are optional; consumers
without support ignore them.

- **Row links**: the response root's `row_links` array offers, on every row, an action that opens another Function of
  the same node with chosen selections:

  ```json
  "row_links": [{
    "name": "Query Plan",
    "help": "Show the plan of this statement",
    "function": "postgres:query-plan",
    "selections": [
      {"param": "__job", "selection": "__job"},
      {"param": "statement", "column": "rowId"}
    ]
  }]
  ```

  - `function` is the target's public name; `name` labels the action and `help` is an optional tooltip.
  - Each `selections` item sets the target selector `param` from exactly one source: `column`, the row's value of
    that column (sent as a string; a `dummy` column works), or `selection`, the current value of that selector of the
    request (such as the job).
  - A source without a value, such as an empty cell or `__job` where the Function has no job selector, leaves that
    target selector out. The link replaces the target's held selections; the target applies its defaults to the rest
    and validates the values like any request. The link's selections are one change: `depends_on` never unsets a value
    the link sets, such as a `statement` set together with `__job`.
  - The linked value must equal the target's option ID, so the target's selector can show it as selected.
  - Info responses never carry row links. Go structured responses set `FunctionResponse.RowLinks`; the framework
    rejects a link with a missing name, function or param, a param set twice, other than exactly one source, an
    unknown column, or a selection naming a selector the response lacks (other than the job selector). The go.d
    event-journal logs handler declares links through `eventjournal.LogsConfig.RowLinks`, on the data responses that
    have the columns they read.
- **Comparisons**: a column's `compare_with` names another column of the same response that holds an earlier
  version of its value, such as a previous and a current plan. A row whose values of both columns are non-empty
  strings may offer a comparison (old side the named column); other rows offer nothing. It is presentation only. The
  go.d event-journal logs handler declares pairs through `eventjournal.LogsConfig.CompareColumns`.

Consumers resolve the column keys these fields name through the same key transform they apply to the `columns` map
(see [Error Responses](#error-responses) for the camelization note).

### Tree Rows

A table data response whose rows form a hierarchy, such as the nodes of a query plan, may ask for a tree. It is
optional and presentation only; consumers without support show the plain list.

- **Declaration**: one column's `tree_parent` names another column of the same response that holds each row's parent,
  as the parent row's value of the response's `unique_key` column. The declaring column is the one drawn as a tree:

  ```json
  "columns": {
    "Order":  {"index": 0, "name": "Position", "type": "integer", "unique_key": true, "visible": false},
    "Node":   {"index": 1, "name": "Plan node", "type": "string", "tree_parent": "Parent"},
    "Parent": {"index": 2, "name": "Parent node", "type": "integer", "visible": false}
  },
  "data": [[1, "Hash Join", null], [2, "Seq Scan on orders", 1], [3, "Hash", 1]]
  ```

- **Roots**: a row whose parent value is empty, or names no row (for example a row filtered out), is a top-level row.
- **Order**: rows show depth first, each under its parent, in the rows' order.
- **When it shows**: the dashboard draws the tree, with a guide line per level and collapsible subtrees, only while
  the table is in its default sort (`default_sort_column`) or unsorted and not grouped; any other sort or a grouping
  shows the plain list. It drops leading spaces of the tree column's values, so send them without indentation.
- **Validation**: at most one column declares `tree_parent`, it names another column, and the response has a
  `unique_key` column. Go structured responses set `funcapi.ColumnMeta.TreeParent` (or `Column.TreeParent`); the
  framework answers a managed data response that breaks these rules with 500. A `RawResponse` envelope passes through
  unchecked.
- The column key in `tree_parent` resolves through the same key transform as the `columns` map, like the keys
  `row_links` and `compare_with` name.

## Chart and Grouping Configuration

### Chart Definition

```json
{
  "charts": {
    "resource_usage": {
      "name": "Resource Usage",
      "type": "stacked-bar",
      "columns": ["cpu", "memory", "disk"],
      "groupBy": "column",
      "aggregation": "sum"
    },
    "status_distribution": {
      "name": "Status Distribution", 
      "type": "doughnut",
      "columns": ["count"],
      "groupBy": "all",
      "aggregation": "count"
    }
  },
  "default_charts": [
    ["resource_usage", "service_type"],
    ["status_distribution", "status"]
  ]
}
```

### Grouping Configuration

```json
{
  "group_by": {
    "aggregated": [
      {
        "id": "by_service",
        "name": "By Service Type",
        "column": "service_type"
      },
      {
        "id": "by_status", 
        "name": "By Status",
        "column": "status"
      }
    ]
  }
}
```

## Backend Implementation Examples

### C Code for Simple Tables

```c
// Add a progress bar column
buffer_rrdf_table_add_field(
    wb, field_id++, "cpu", "CPU Usage",
    RRDF_FIELD_TYPE_BAR_WITH_INTEGER,
    RRDF_FIELD_VISUAL_BAR,
    RRDF_FIELD_TRANSFORM_NUMBER,
    2, "%", 100.0, RRDF_FIELD_SORT_DESCENDING, NULL,
    RRDF_FIELD_SUMMARY_SUM,
    RRDF_FIELD_FILTER_RANGE,
    RRDF_FIELD_OPTS_VISIBLE, NULL
);

// At the index declared by the rowOptions column, append the styling object.
buffer_json_add_array_item_object(wb);
buffer_json_member_add_string(wb, "severity", "critical");
buffer_json_object_close(wb);
```

### Using the Facets Library (Log Explorers)

```c
// Initialize facets for log exploration
FACETS *facets = facets_create(...);

// Set up query search
facets_set_query(facets, query_string);

// Add a faceted field
facets_register_facet_id(facets, "level", 
    FACET_KEY_OPTION_FACET | FACET_KEY_OPTION_FTS | FACET_KEY_OPTION_REORDER);

// Generate the response
facets_table_config(facets, wb);
```

## Error Handling

Always handle the info request first:

```json
{
  "v": 3,                    // Enable POST requests
  "status": 200,
  "type": "table", 
  "has_history": false,      // or true for log explorers
  "help": "Function description",
  "accepted_params": [...],
  "required_params": [...]
}
```

### Complete Info Response Example

```json
{
  "v": 3,
  "status": 200,
  "type": "table",
  "has_history": true,
  "help": "System log explorer with faceted search",
  "accepted_params": [
    "info", "after", "before", "direction", "last", "anchor", 
    "query", "facets", "histogram", "if_modified_since", 
    "data_only", "delta", "tail", "sampling"
  ],
  "required_params": [
    {
      "id": "unit",
      "name": "System Unit",
      "type": "select", 
      "options": [
        {"id": "nginx.service", "name": "Nginx"},
        {"id": "mysql.service", "name": "MySQL"}
      ]
    }
  ]
}
```

**Critical Fields:**
- `"v": 3` enables POST requests with JSON payloads
- `accepted_params` determines which parameters the function accepts
- `required_params` generates filter UI and validates execution

For a GET-only snapshot such as `java:applications`, return `"v": 1` in both the info and data
responses. Cloud can switch to POST on the next refresh if either response advertises v3.
Cloud also sends time bounds on metadata requests, for example `info after:-900 before:0`.
Accept these hints on info even when `has_history` is false. Leave `accepted_params` empty
if the data request takes no arguments. Test several refreshes after the initial load.

### Accepted Option Forms

Functions may describe existing alternate input forms in `required_params`:

- An option's optional `aliases` array lists alternate IDs accepted for that option. For example, the
  network-connections `container` option accepts `container_name`.
- A selector's optional `value_separator` describes an accepted encoding of several values in one string. The
  network-connections `sockets` and `protocols` selectors declare `","`.
- When consumers normalize values against this metadata, option IDs are opaque. An exact canonical ID takes
  precedence over alias matching and joined-value splitting.
  A job named `beta rack,1` is still one job; `prod-a` and `prod_a` remain distinct IDs.
- An alias advertised by several options does not uniquely identify any option. Consumers must not select one
  arbitrarily or invent aliases by replacing punctuation.
- Consumers split a joined value only when the selector declares its separator and the whole string is not an exact ID.
  Omitting `value_separator` does not implicitly permit comma splitting. Array entries remain literal unless that
  producer declares an accepted alternate encoding.

These are discovery declarations, not changes to the Function parser or permission to reject previously accepted
requests. A producer must advertise only forms its request path actually accepts. The Go `ParamConfig.RequiredParam`
serializer exposes `ValueSeparator` and `ParamOption.Aliases` without changing `ResolveParam` behavior. Existing
clients can continue selecting and sending canonical option IDs without using this optional metadata.

Transport matters when sending the normalized values. Go structured Functions preserve each ID literally in
JSON `selections`. Their legacy command arguments split commas before job or option resolution, even when the selector
does not declare `value_separator`. Use JSON selections for IDs containing commas: `{"selections":{"__job":["beta,1"]}}`
selects that one job, whereas the command argument `__job:beta,1` is split and rejected as multiple job values.

### Selector Relationships

A selector may declare three optional relationships with the producer. They describe how the producer reads its
input; they do not change Function request parsing.

```json
{
  "id": "plan",
  "name": "Plan",
  "type": "select",
  "depends_on": ["statement"],
  "unset_on_not_found": true,
  "accepts_unlisted": true,
  "options": [{"id": "auto", "name": "Automatic", "defaultSelected": true}]
}
```

- `depends_on` lists other selectors of the same Function, or the framework job selector `__job`, whose current
  values this selector's choices belong to. When one of them changes, the consumer unsets this selector and leaves it
  out of requests until it is chosen again; the producer applies its default, and the consumer may show the option the
  latest response marks `defaultSelected` without storing it. The rule is transitive.
- `unset_on_not_found` means the producer answers a data request with status 404 when a value it received for this
  selector no longer exists, and returns its current selectors in successful data responses. On such a 404 the
  consumer unsets the most specific held value the request carried (one no other carried flagged selector depends on)
  and requests again. A 404 does not say which value is gone, and framework 404s look the same, so a consumer should
  show the response's `errorMessage` with what it unset.
- `accepts_unlisted` means the producer also accepts values its options do not list, such as a statement opened from
  another Function. The consumer keeps such a held value and sends it. A value matching a disabled option stays
  unselectable.

The Go `ParamConfig` fields are `DependsOn`, `UnsetOnNotFound` and `AcceptsUnlisted`. Managed info and data
responses reject a `depends_on` entry that names an unknown selector, the selector itself, or a cycle (500); the job
selector ID (`funcapi.JobParamID`) is accepted even where the framework adds no job selector. A static declaration
that fails this check fails Function registration.

`UnsetOnNotFound` and `AcceptsUnlisted` require `RawRequest`. The framework validates a structured request against the
selector options before `Handle` runs, so an unlisted value, or one no longer listed, gets 400 there and never reaches
the handler. A structured method that declares either flag fails Function registration, or its managed response fails
with 500. A `RawResponse` envelope passes through unchecked, as for every other field.

### Topology Focus Controls

A `select` or `multiselect` may declare optional `focus` metadata. `role: "roots"` identifies a graph-root selector
with an explicit unfocused option, source-actor bindings and traversal policy; `role: "depth"` identifies its
single-select hop limit and unlimited option. Without this declaration, a selector remains an ordinary source-side
control. The schema validates the descriptor structure; Go managed declarations and responses also validate its
option IDs and role relationships. This metadata does not change Function request parsing or implement filtering.

The [topology contract](/src/plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md#aggregate-first-focus) owns binding resolution,
aggregate-first ordering and traversal semantics. Direct Agent clients keep sending the existing selectors; cloud
consumers must implement that contract before withholding focus controls from fan-out requests. Data response
metadata may refine the info response's choices and policy for the actual map returned.

### Error Responses

For errors, return:

```json
{
  "status": 400,
  "errorMessage": "Descriptive error message"
}
```

**Compatibility note (cloud-frontend):**
- The Functions UI expects `errorMessage` (camelCase). It camelizes the keys of info, data and error responses at every
  depth (`unique_view` becomes `uniqueView`, `__job` becomes `_Job`; values are unchanged), including the keys of the
  `columns` map, so values that name a column are resolved through the same transform. Data responses keep the keys
  under `histogram`, `_auxiliary` and `presentation` as sent, and topology responses also those under `data`.

### Performance Optimization

**For Large Datasets:**

1. **Enable Sampling**:
```json
{
  "accepted_params": ["sampling"],
  "sampling": 10  // 1 in 10 sampling
}
```

2. **Use Delta Updates**:
```json
{
  "if_modified_since": 1697644320000000,
  "delta": true,
  "data_only": true
}
```

3. **Implement Tail Limiting**:
```c
// Limit tail data to prevent memory issues
if (tail_mode) {
    limit_results_to(500);
}
```

4. **Support Anchor Pagination**:
```json
{
  "pagination": {
    "enabled": true,
    "column": "timestamp", 
    "key": "anchor",
    "units": "timestamp_usec"
  }
}
```

## Best Practices Summary

### For Simple Tables
1. Always include one `unique_key` column
2. Use `bar-with-integer` for metrics shown as bars; set `max` when the scale is fixed, such as 100 for percentages
3. Add `filter: "range"` for numbers, `"multiselect"` for categories
4. Use `rowOptions` for status indication
5. Set meaningful `default_sort_column`
6. Define column `summary` types for grouping (SUM for metrics, COUNT for processes)
7. Add charts for key metrics with appropriate `groupBy` and `aggregation`
8. Include `group_by` options for common analysis patterns

### For Log Explorers  
1. Set `has_history: true`
2. Use microsecond timestamps with `datetime_usec`
3. Mark important fields with `"fts"` for search
4. Use `filter: "facet"` instead of `"multiselect"`
5. Include proper facets with counts
6. Implement anchor-based pagination

### General
1. Test with `?info` requests first
2. Include helpful `help` text
3. Handle errors gracefully
4. Use appropriate `units` for clarity
5. Follow existing function patterns in your codebase


---

This guide covers everything you need to build both simple monitoring functions and advanced log explorers. For implementation details and edge cases, see [FUNCTIONS_REFERENCE.md](/src/plugins.d/FUNCTION_UI_REFERENCE.md).
