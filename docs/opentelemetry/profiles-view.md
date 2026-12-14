# Profiles View

The Profiles view of the Netdata dashboard shows the profiles that a node stores: which functions use the CPU, for
which service, container or thread, and how that changed between two periods. It reads the profiles from the node on
each query, through the [`otel-profiles` Function](/docs/opentelemetry/otel-profiles-function.md).

:::note

Continuous profiling is a preview. The Profiles view is behind a feature flag in Netdata Cloud and is not available
to all Spaces. Its controls can change. See [Limitations](#limitations).

:::

## Before you start

- A node must store profiles. See [Whole-Host Profiling with eBPF](/docs/opentelemetry/whole-host-profiling.md) or
  [Profiles Ingestion and Storage](/docs/opentelemetry/profiles-ingestion-and-storage.md).
- You must be signed in to Netdata Cloud, as a user of the Space of the node with permission to view sensitive data.
  The Space needs a paid plan or an active trial. Without these, the view shows a sign-in or a plan message in place
  of the profiles.
- The view shows one node at a time.

## The parts of the view

| Part | What it does |
|:-----|:-------------|
| Time picker | Sets the time range of the query |
| Profile type selector | Selects one of the stored profile types, for example `samples` (on-CPU) or `off_cpu` |
| Filter bar | Keeps or removes samples by the value of a field |
| Group by | Splits the total by the values of one field |
| Timeline | Shows the value over time; select a part of it to change the time range |
| Flame graph | Shows the call tree of all the selected samples |
| Top functions table | Lists the functions by their own and their total value |
| Sandwich view | Shows the callers and the callees of one function |
| Comparison | Compares the selection with a baseline |

The layout control shows the flame graph, the table, or both. The call tree is also available as a table with rows
that expand.

The address of the page holds the state of the view: time range, profile type, filters, grouping, comparison and
zoom. Copy it to share the same view with another user of the Space.

## Flame graph

Each box is a function in a call stack. The root, `all`, is at the top, and each row below holds the functions that
the row above calls. The width of a box is the total value of the function at that place in the tree: its own value
and the value of everything it calls. A wide box at the bottom of a stack is a function that itself uses a lot of CPU.

| Action | Result |
|:-------|:-------|
| Click a box | Zooms to that function. A breadcrumb shows the path, and a reset control returns to the root. |
| Hover a box | Shows the name, the source file when it is known, the runtime, the own and total values and their share |
| Search | Highlights the functions whose name or source file matches, shows their share of the total, and steps to the next or the previous match |
| Colour by | Colours the boxes by runtime, by package, by own value or by total value |
| Order | Orders the children of a box by value or by name |
| Label alignment | Keeps the start or the end of long names visible |

The menu of a box has these actions: Zoom, Sandwich view, Exclude, Hide frame, Highlight, Copy function name,
Collapse recursion and Pin details. The menu also shows the source file of the function.

A function has a source file only when the sender names one: `ebpf-profiler.plugin` does for Go and for interpreted
and managed runtimes, not for native and kernel functions. Two functions with the same name in two files are two
boxes. Line numbers are not available.

Two kinds of boxes are not functions:

- `other` holds the children that the node left out to keep the answer small. Their value is counted. Zoom into the
  parent, or narrow the filters, to see them.
- A box named `file+0xaddress` is a native function without a name: the executable has no symbol table. These boxes
  are shown muted.

## Top functions and the sandwich view

The table lists the functions of the selection, with their source file when it is known, and two values:

| Column | Meaning |
|:-------|:--------|
| Self | The value of the samples in which the function is the last frame of the stack: the time in its own code |
| Total | The value of the samples in which the function is anywhere in the stack. A recursive function is counted one time for each sample. |

Sort by Self to find the functions that use the CPU themselves. Sort by Total to find the functions under which the
CPU is used.

The sandwich view answers "who calls this function, and what does it call" for one function, over all the places it
has in the tree. Open it from the menu of a box or from a row of the table. It shows the callers above the function
and the callees below it, and its header names the function and its source file. The node computes it from all the
samples of the selection, not from the tree on screen.

## Filters

A filter is a field, an operator and one or more values. Several values of one filter are alternatives. Several
filters must all match.

| Operator | Keeps the samples whose field |
|:---------|:------------------------------|
| `=` | Is equal to one of the values |
| `!=` | Is present and is equal to none of the values |
| `=~` | Contains one of the values, without regard to case |
| `!~` | Is present and contains none of the values |

The filter bar offers the common fields first: service, executable, container name, systemd unit, host, container ID,
process ID, thread, trace and span, and the Kubernetes namespace, pod, container and controller when the node has
samples with them. Every other stored field can be used too. The view suggests the values that the
node has for a field in the selected time range.

A negative operator does not match a sample that lacks the field. For example, `container.name != x` returns only
samples of containers.

## Group by

Group by splits the selection by one field: service, executable, container, systemd unit, thread or host, and the
Kubernetes fields when the node has samples with them. The view then shows:

- The timeline, stacked by group, as absolute values or as a share of the total.
- A table of the groups with their value and share. Each row has actions to include the group as a filter, to exclude
  it, and to compare it.

The view shows the 10 largest groups. The rest is added up in a row named `other`. The samples that do not have the
field are in a row named `(none)`.

The flame graph and the top functions stay those of the whole selection. To see the flame graph of one group, include
it as a filter.

## Timeline

The timeline shows the value of the selected profile type over the time range. Drag over a part of it to set the time
range to that part.

The Overlays switch adds, on the same time axis:

- Markers for the alert transitions of the node. These need Netdata Cloud, and with several nodes selected they are
  those of the first node. See the [Alerts tab](/docs/dashboards-and-charts/alerts-tab.md).
- A strip with the anomaly rate of the node. See the
  [Anomaly Advisor](/docs/dashboards-and-charts/anomaly-advisor-tab.md).

With a comparison, the timeline also shows the baseline as a stepped line.

## Comparison

A comparison shows what changed between the selection and a baseline. The baseline can differ from the selection in
its time range, in its filters, or in both:

| Baseline | Use it to |
|:---------|:----------|
| Previous period | Compare a period with the one of the same length before it |
| Custom time range | Compare with a known good period, for example before a deployment |
| Own filters | Compare two services, containers or versions over the same time |

The flame graph is then coloured by the change of each function's share of the total, not by the change of its
absolute value, so two periods with a different load can be compared.

- The colour scale ends at a change of 5 percentage points.
- A function is neutral when its change is below 0.2 percentage points, or within twice the sampling error.
- Functions that only the selection has are marked as new. Functions that only the baseline has are marked as gone.
- The table has columns for the baseline and for the difference, absolute or relative.

## From a trace to its profile

When the samples of a process carry trace and span IDs, the detail of a span in the Traces view has a Profile button.
It opens the Profiles view with filters for the trace ID and the span ID and a time range of 15 seconds around the
span. A link of the form `/profiles?trace_id=...&span_id=...` does the same.

Most samples carry no trace ID: the sender must attach them. See the limitations of
[whole-host profiling](/docs/opentelemetry/whole-host-profiling.md#limitations).

## Exports

| Export | Format |
|:-------|:-------|
| Folded stacks | Text, one stack and its value on each line; copy it or download it as `.folded.txt` |
| Image | PNG of the flame graph |
| Data | JSON, as the node returned it |
| pprof | `.pb.gz`, in browsers that support `CompressionStream` |

An export holds what the view shows: the tree of the answer, with its `other` boxes, not every stored sample.

## Partial answers

The view tells you when an answer does not cover all the samples of the selection, and why:

| Reason | Meaning | What to do |
|:-------|:--------|:-----------|
| Work limit | The selection has more samples than one query reads | Use a shorter time range or more filters |
| Busy | The node already runs the maximum number of profile queries | Try again |
| Remote data unavailable | A part of the data is in object storage and could not be read | Check the remote storage of the node |
| Source failure | A stored file could not be read | Check the Agent journal of the node |

## Limitations

- One node at a time. Profiles of several nodes are not merged.
- No line numbers. A source file only for the functions whose sender names one, and only for samples stored since
  the node stores source files.
- No flame graph per group, no side-by-side comparison, and no option to hide small functions.
- No SVG export.
- Alert markers need Netdata Cloud. The anomaly strip was not checked with real data.
- A filter on a trace or span ID finds samples only when the sender attached the IDs.
- Access requires a Netdata Cloud sign-in and a paid plan or a trial, as for traces.

## Where to next

- [Whole-Host Profiling with eBPF](/docs/opentelemetry/whole-host-profiling.md) — collect profiles.
- [Profiles Ingestion and Storage](/docs/opentelemetry/profiles-ingestion-and-storage.md) — retention and sizing.
- [`otel-profiles` Function Reference](/docs/opentelemetry/otel-profiles-function.md) — the API behind the view.
