# `otel-profiles` Function Reference

`otel-profiles` is the Netdata Function that queries the OpenTelemetry profiles a node stores. The
[Profiles view](/docs/opentelemetry/profiles-view.md) uses it, and you can call it from your own tools. One call
returns, for one profile type, a time range and a set of filters: the merged call tree, the top functions, a
timeline, and optionally a comparison with a baseline, a breakdown by one field, and the callers and callees of one
function.

:::note

Continuous profiling is a preview. This Function has no compatibility guarantee yet: request keys and response
fields can change between Netdata versions. Read `accepted_params` from the `info` answer to detect what a node
supports.

:::

## Access

| Property | Value |
|:---------|:------|
| Name | `otel-profiles` |
| Provided by | The OpenTelemetry plugin (`otel-plugin`), on nodes where it runs |
| Scope | One node per call. The Function reads the profiles stored on the node that answers. |
| Required access | A signed-in Netdata Cloud user, of the same Space as the node, with permission to view sensitive data, on a Space with a paid plan or an active trial |

These are the same requirements as for the `otel-traces` Function. A call that does not meet them is refused before
it reaches the plugin: a call to the Agent without a Netdata Cloud sign-in is answered with HTTP status 412.

## Call the Function

Send the request as a JSON object in the body of a `POST`:

| Through | Request |
|:--------|:--------|
| Netdata Cloud | `POST /api/v2/nodes/{nodeId}/function?function=otel-profiles` with a Cloud API token. See [API tokens](/docs/netdata-cloud/authentication-and-authorization/api-tokens.md). |
| The Agent | `POST /api/v3/function?function=otel-profiles` on port 19999, with a bearer token of a signed-in Cloud user. See [bearer token protection](/docs/netdata-agent/configuration/secure-your-netdata-agent-with-bearer-token.md). |

```bash
curl -s -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  "https://app.netdata.cloud/api/v2/nodes/$NODE_ID/function?function=otel-profiles" \
  -d '{"after": -900, "max_nodes": 500}'
```

The Function has three modes. A request without a mode key is a view request.

| Mode | Key | Answers |
|:-----|:----|:--------|
| View | none | The call tree, top functions and timeline of a selection |
| Info | `info` | What the Function accepts, and the profile types the node stores |
| Suggest | `suggest` | Field names, or the values of one field, for filter controls |

## Request

Top-level keys:

| Key | Type | Modes | Default | Meaning |
|:----|:-----|:------|:--------|:--------|
| `after` | integer | view, suggest | 900 seconds before `before` | Start of the time range, in Unix seconds. A negative value is relative to `before`. `0` means not set. |
| `before` | integer | view, suggest | now | End of the time range, in Unix seconds. A negative value is relative to now. `0` means not set. |
| `conditions` | array | view, suggest | none | The filters. See [Conditions](#conditions). |
| `profile_type` | string | view, suggest | The type with the most samples in the time range | The profile type to read, for example `samples` or `off_cpu` |
| `max_nodes` | integer | view | 4000 | The largest number of nodes of the tree. Values are held to the range 100 to 20000. |
| `max_functions` | integer | view | 100 | The number of top functions. At most 1000. `0` returns none. |
| `diff` | object | view | none | The baseline of a comparison. See [Comparison](#comparison). |
| `group_by` | string | view | none | The name of one stored field to break the selection down by. See [Groups](#groups). |
| `max_groups` | integer | view | 10 | The number of groups to list. Values are held to the range 1 to 50. |
| `focus` | object | view | none | `{"name", "kind", "file"}`: one function to return the callers and callees of. See [Focus](#focus). |
| `tenant` | string | all | `default` | The tenant whose profiles the call reads, on a node with OTLP tenants. It selects data; it is not an access control. |
| `info` | object | info | | `{}`. Selects the info mode. |
| `suggest` | object | suggest | | Selects the suggest mode. See [Suggest](#suggest). |

Rules:

- An unknown top-level key is ignored. An unknown key inside `conditions`, `diff`, `focus`, `suggest` or `info` is an
  error.
- `info` and `suggest` cannot be used together, and neither accepts `diff`, `max_nodes`, `max_functions`, `group_by`,
  `max_groups` or `focus`.
- A request has at most 32 conditions, a condition has at most 64 values, and a key, a value, a profile type, a
  function name or a source file has at most 1024 bytes.
- The node moves the start and the end of the time range outward to the edges of the timeline buckets. The answer
  carries the time range it used.

### Conditions

```json
{"conditions": [
  {"key": "resource.attributes.container.name", "op": "=", "values": ["web", "api"]},
  {"key": "attributes.thread.name", "op": "!~", "values": ["gc"]}
]}
```

| Operator | Matches a sample whose field |
|:---------|:-----------------------------|
| `=` | Is equal to one of the values |
| `!=` | Is present and is equal to none of the values |
| `=~` | Contains one of the values, without regard to case |
| `!~` | Is present and contains none of the values |

The values of one condition are alternatives. All conditions must match.

A key is the name of a stored field, exactly as stored: `profile.type`, `profile.unit`, `resource.attributes.*`,
`scope.*` or `attributes.*`. The suggest mode lists the names a node has.

Two keys are not stored fields: `trace_id` (32 hexadecimal characters) and `span_id` (16 hexadecimal characters).
They select the samples that the sender linked to a span, and they accept only the `=` operator. The node compares
them sample by sample over the time range, because there is no index of these IDs. Use a short time range.

## View response

```json
{
  "status": 200,
  "type": "profiles",
  "data": {
    "profile_type": "samples",
    "unit": "count",
    "profile_types": [{"name": "samples", "unit": "count", "rows": 1200, "total": 1900}],
    "window": {"after": 1700000000, "before": 1700000900},
    "total": 1900,
    "rows": 1200,
    "tree": {
      "names": ["all", "", "main", "native", "work", "other"],
      "name": [0, 2, 4, 5],
      "kind": [1, 3, 3, 1],
      "parent": [-1, 0, 1, 1],
      "self": [0, 100, 1500, 300],
      "total": [1900, 1900, 1500, 300]
    },
    "top_functions": {"name": [4, 2], "kind": [3, 3], "self": [1500, 100], "total": [1500, 1900]},
    "timeline": {"bucket_start_s": 1700000000, "bucket_width_s": 15, "values": [30, 31, 29]},
    "status": {"complete": true}
  }
}
```

The example is shortened and its values are made up.

| Field | Meaning |
|:------|:--------|
| `profile_type`, `unit` | The profile type that the answer is about, and the unit of its values |
| `profile_types` | Every profile type that the selection has, with its number of samples (`rows`) and its value (`total`) |
| `window` | The time range the node used, in Unix seconds |
| `total`, `rows` | The value and the number of the selected samples of the answered type |
| `tree` | The merged call tree. See below. |
| `top_functions` | The functions with the largest own value. See below. |
| `timeline` | The value in each time bucket: `values[i]` is the bucket that starts at `bucket_start_s + i * bucket_width_s` |
| `status` | Whether the answer covers the whole selection. See [Answer status](#answer-status). |

Values are 64-bit integers. A JavaScript client reads values above 2^53 rounded.

The node picks the bucket width: the widest of a fixed list of widths that gives at least 60 buckets. A time range of
15 minutes has buckets of 15 seconds, one hour has buckets of 60 seconds, and 24 hours has buckets of 900 seconds.

### Tree

The tree is columnar: node `i` is described by element `i` of each array.

| Column | Meaning |
|:-------|:--------|
| `names` | A table of strings. `name` and `kind` hold indexes into it. |
| `name[i]` | The function name of the node |
| `kind[i]` | The runtime of the frame, for example `native`, `kernel` or `jvm`; empty for nodes that are not frames |
| `file[i]` | Optional. The source file of the function; the empty string when it is not known. See [Source files](#source-files). |
| `parent[i]` | The index of the parent node; `-1` for the root. A parent always comes before its children. |
| `self[i]` | The value of the samples whose stack ends at this node |
| `total[i]` | The value of the node and of all the nodes below it |

Node 0 is the root, named `all`; its `total` is `data.total`. When the tree has more nodes than `max_nodes`, the node
keeps the largest ones and adds up the rest of the children of a parent in one child named `other`. The totals stay
exact.

### Top functions

`top_functions` is columnar too, and `name`, `kind` and the optional `file` are indexes into `tree.names`. A function
is a name, a kind and a source file, wherever it is called from.

- `self` is the value of the samples in which the function is the last frame.
- `total` is the value of the samples whose stack has the function. A sample counts one time, even when the function
  recurs in it.

The values come from all the selected samples, so `max_nodes` does not change them. The list is ordered by `self`,
largest first.

### Source files

A function is identified by three things: its name, its kind, and the source file that defines it, as the sender
named it (a path or a bare file name). There are no line numbers.

- The file is known only where the sender names one. `ebpf-profiler.plugin` does for Go and for interpreted and
  managed runtimes, not for native or kernel frames. Samples stored before the node stored source files have none.
- Two functions with one name and kind in two files are two functions: two nodes under one parent, and two entries
  of `top_functions`. A function without a known file is distinct from one with the same name and kind and a known
  file.
- `file[]` is a column of `tree`, of `top_functions` and of the two trees of `focus`. Each element is an index into
  the `names` table of its tree; the string is the source file, or the empty string when it is not known. The root
  `all` and the `other` nodes have no file.
- The column is optional in each of these objects on its own. It is present when at least one entry of that object
  has a known file, and absent otherwise. Read an absent column as "no file known". `top_functions` can have the
  column when `tree` does not.
- `info` has no key for source files: detect them by the column.
- The source file is not a stored field of the samples: `conditions`, `group_by` and `suggest` do not accept it.

## Comparison

`diff` names a second selection, the baseline:

```json
{"after": -900, "diff": {"after": -1800, "before": -900}}
```

| Key of `diff` | Default |
|:--------------|:--------|
| `after`, `before` | The top-level time range, when both are not set |
| `conditions` | The top-level conditions, when absent |

The answer then has, in addition:

- `baseline`: `{window, total, rows, timeline}` of the baseline selection.
- `baseline_self[]` and `baseline_total[]` in `tree` and in `top_functions`. The tree holds the functions of both
  selections. A function that only one selection has carries zeros for the other.

The Function returns values, not differences. To compare two selections with a different total, compare shares:
`total[i] / data.total` with `baseline_total[i] / baseline.total`.

## Groups

With `group_by`, the answer has `groups`, the selected samples of the answered profile type broken down by the
values of the field:

| Field of `groups` | Meaning |
|:------------------|:--------|
| `key` | The field |
| `values[]` | The listed values of the field, by `total`, largest first |
| `total[]`, `rows[]` | The value and the number of samples of each listed value |
| `series[][]` | The value of each listed value in each bucket of `timeline` |
| `other` | `{total, rows, series, count}`: the sum of the values that are not listed. `count` is how many there are. |
| `truncated` | `true` when the selection has more than 10,000 distinct values. The rest is in `other`, without being counted in `other.count`. |

- A sample without the field is in the group of the empty string.
- The sums are exact: the listed totals and `other.total` add up to `data.total`.
- With `diff`, `groups` also has `baseline_total[]` and `other.baseline_total`.
- `trace_id` and `span_id` cannot be used in `group_by`.
- A grouped query reads one more column. It reaches the work limit at half the number of samples.

## Focus

With `focus`, the answer has `focus`, about one function as `top_functions` lists it.

| Key of `focus` | Required | Meaning |
|:---------------|:---------|:--------|
| `name` | yes | The function name |
| `kind` | yes | The kind; can be the empty string |
| `file` | no | The source file. With it, the focus is the function of that name and kind in that file; the empty string selects the function without a known file. Without it, or with `null`, the focus is every function of that name and kind, in any file, taken as one. |

| Field of `focus` | Meaning |
|:-----------------|:--------|
| `self`, `total` | The values of the function, as in `top_functions` |
| `occurrences` | The number of distinct call stacks of the selection that have the function |
| `callees` | A tree in the format of `tree`, the optional `file` column included, with its own `names`. Node 0 is the function as the request named it; below it are the functions it calls. |
| `callers` | A tree in the same format. Node 0 is the function; its children are its callers, and their children are the callers of those. |

Both trees come from all the selected samples, and each is limited to `max_nodes` on its own. A function that no
sample has gives zeros and two trees of one node. With `diff`, `focus` and its trees also have `baseline_self` and
`baseline_total`.

Without `file` in the request, `self`, `total` and `occurrences` are sums over the functions of that name and kind in
all files, and each sample counts one time.

## Info

```json
{"info": {}}
```

A `GET` of the Function with the argument `info` gives the same answer.

| Field | Value |
|:------|:------|
| `mode` | `info` |
| `type` | `profiles` |
| `version` | `1` |
| `v` | `3` |
| `has_history` | `true` |
| `accepted_params` | The top-level request keys the node accepts. Use it to detect `group_by`, `max_groups` and `focus`. |
| `required_params` | Empty |
| `profile_types` | `[{name, unit, rows}]`: every profile type in the stored profiles of the tenant, most samples first |
| `query_status` | Whether every stored file was read. See [Answer status](#answer-status). |

The info mode reads the index of every file on the local disk and no sample. It does not download files from object
storage.

## Suggest

```json
{"after": -3600, "suggest": {"key": "resource.attributes.container.name", "term": "web", "max_items": 20}}
```

| Key of `suggest` | Meaning |
|:-----------------|:--------|
| `key` | The field to list the values of. Without it, the answer lists field names. |
| `term` | Text that the listed items must contain |
| `max_items` | The largest number of items. Default and maximum: 200. |

The suggestions come from the samples that the top-level `after`, `before`, `conditions` and `profile_type` select.
For the values of a field, the conditions on that same field are left out, so the values that are not selected stay
in the list.

| Field of the answer | Meaning |
|:--------------------|:--------|
| `keys` | Field names, in a request without `key` |
| `values` | `[{value, rows}]`, in a request with `key`. `rows` is the number of samples with the value, or `0` when the node did not count it. |
| `truncated` | More items exist than the answer lists |
| `query_status` | See [Answer status](#answer-status) |

The suggest mode does not download files from object storage.

## Answer status

`data.status` of a view answer, and `query_status` of the other modes, is one of:

```json
{"complete": true}
```

```json
{"partial": ["work_ceiling"]}
```

A partial answer has HTTP status 200 and holds the data that was read. Its sums cover that data only.

| Reason | Meaning | What to do |
|:-------|:--------|:-----------|
| `work_ceiling` | The selection is larger than one query reads: 4,000,000 samples, or half of that with `group_by` | Use a shorter time range or more conditions |
| `busy` | The node runs the maximum number of these queries: two views, and two info or suggest calls. The answer is empty. | Repeat the call |
| `remote_unavailable` | Files of the selection are in object storage and were not read | Check the remote storage of the node. Info and suggest never read these files. |
| `source_failure` | A stored file could not be read | Check the Agent journal of the node |
| `cancelled` | The call was cancelled before it finished | Repeat the call, with a smaller selection when it was slow |

## Errors

| Status | When |
|:-------|:-----|
| 400 | The request is not valid. The message starts with `invalid otel-profiles request:` and names the key. Also when a view needs more data from object storage than the download cache holds: narrow the time range, or raise `remote_storage.read_cache_max_size`. |
| 403 | Through Netdata Cloud, when the Space has no paid plan or trial |
| 412 | At the Agent, when the caller is not a signed-in Netdata Cloud user with the required access |

## Limitations

- One node per call. The Function does not merge the profiles of several nodes.
- No line numbers. A source file only for the functions whose sender names one.
- No conditions, grouping or suggestions on the source file.
- Conditions on `trace_id` and `span_id` are not indexed.
- No stable contract during the preview.

## Where to next

- [Profiles View](/docs/opentelemetry/profiles-view.md) — the dashboard that uses this Function.
- [Profiles Ingestion and Storage](/docs/opentelemetry/profiles-ingestion-and-storage.md) — the stored fields.
- [Functions](/docs/top-monitoring-netdata-functions.md) — what Netdata Functions are.
