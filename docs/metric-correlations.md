# Metric Correlations

Highlight a time window on any chart, and Metric Correlations compares every metric of the nodes in view in that
window with the period just before it, called the baseline. It scores each metric by how differently it behaved and
filters the dashboard to the metrics that changed the most. It answers "what else changed when this spike happened?"
across all contexts of the selected nodes, not only the chart you highlighted. It uses the same scoring engine as the
Anomalies tab and Netdata MCP; [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) describes the method.

<!-- SCREENSHOT: Metrics tab with the Correlation bar open, a highlighted window on a chart and the filtered charts below -->

## Where to find it

Metric Correlations is available on the **Metrics** tab of a Room, the **Kubernetes** tab, and the single-node
dashboard. The control depends on the navigation layout of your Space:

| Layout | Control | Where |
|---|---|---|
| Default navigation | toggle **Metric Correlations** | top of the Filters sidebar on the right, above its tabs |
| Newer navigation layout | button **Correlations** | the bar above the charts (the label hides on narrow screens) |

Metric Correlations also works on the dashboard served by an Agent, where it queries that Agent directly.

Three shortcuts open Metric Correlations with a window already set:

- **From a highlight**: highlight a window on a chart with Alt or Cmd + drag (with Metric Correlations on, a plain
  drag is enough). The highlight shows its **Range** and a correlation icon with the tooltip "Run metrics correlation". Clicking the icon turns Metric Correlations on, sets the window and runs at once.
  The icon needs a highlight of at least 15 seconds; shorter highlights show "Metrics correlation: requires 15 secs
  minimum selection".
- **From an annotation**: the correlation icon of an annotation, tooltip "Run metrics correlation at this point", runs
  Metric Correlations on a 5-minute window centered on the annotation. See
  [Chart annotations](/docs/dashboards-and-charts/chart-annotations.md).
- **From an alert**: on the alert page (desktop only), the icon with the tooltip "Run correlations" opens the node's dashboard
  with Metric Correlations on and the window set to the minute before the alert's last status change. Click
  **Find Correlations** there to run it.

<!-- SCREENSHOT: highlight overlay on a chart showing Range and the correlation icon with the "Run metrics correlation" tooltip -->

## Run it

1. Turn on **Metric Correlations**, or click **Correlations**. The Correlation bar replaces the filter summary at the
   top and says "Select a timeframe on any chart and find correlated metrics." Dragging on a chart now selects a window
   instead of panning.
2. Drag across the spike on any chart to highlight the window. See
   [highlighting on charts](/docs/dashboards-and-charts/netdata-charts.md#highlight).
3. Check the window. The bar shows **Selected:** with the start, end and duration, and **Baseline:** with the start,
   end and duration.
4. Optionally set **Method**, **Aggregation** and **Data** (see [Options](#options)).
5. Click **Find Correlations**. While it runs, the bar says "Calculating metric correlations...".
6. Read the dashboard. It shows only the charts that changed, each limited to the dimensions, instances and nodes
   that changed.

- **Find Correlations** stays disabled until a window is highlighted and at least one node you are allowed to view is
  selected. Its tooltip says what is missing: "Select an area of interest on any chart" or "No permitted nodes are
  selected". It is also disabled while a run is in progress.
- A run needs at least 15 data points in the window. With fewer, the Agent answers "Too few points available, at least
  15 are needed."; highlight a longer window.
- After a result is shown, highlighting a new window runs the analysis again at once.
- If the run fails, the bar shows "Unable to calculate correlations. Please try again."

## Options

| Option | Choices | Default | What it changes |
|---|---|---|---|
| **Method** | **Volume**, **KS2** | **Volume** | how a metric's change is scored (see below) |
| **Aggregation** | **Average**, **Median**, **Min**, **Max**, **Stddev** | **Average** | how several data points are combined into one before scoring |
| **Data** | **Metrics**, **Anomaly Rate** | **Metrics** | score the metric values, or the anomaly rate of each metric |

Changing an option before a run keeps it for that run. Changing it after a result is shown runs the analysis again. The
options are disabled while a run is in progress.

**Anomaly Rate** uses the anomaly verdicts that machine learning stores with every sample.

### KS2 and Volume

- **KS2** runs a two-sample Kolmogorov-Smirnov test on how each metric moves from point to point in the window,
  against the baseline. It finds metrics whose behavior changed shape, such as becoming erratic or showing new spikes,
  even when the average stayed the same.
- **Volume** compares each metric's average in the window with its average in the baseline, scaled by the share of
  the window's samples that sit on the same side of the baseline average. It finds metrics that went up or down. A
  metric that was zero in the baseline scores by the share of the window's samples above zero, so Volume also finds metrics
  that switched on.
- With **Data** set to **Anomaly Rate**, Volume ranks only metrics whose anomaly rate went up.

Use **Volume** for sparse metrics and for metrics that switched on or off. Use **KS2** for the rest.

**Find Changes** in the Anomalies tab uses the same two methods, with **KS2** as its default. See
[Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md).

## The baseline

The baseline is the period immediately before the highlighted window. Its length depends on the window:

| Highlighted window | Baseline |
|---|---|
| Shorter than 1 hour | 4 times the window |
| From 1 hour to less than 6 hours | 2 times the window |
| 6 hours or longer | equal to the window |

You do not set the baseline. The bar shows it before you run.

## Read the result

- The bar says "Analysed N and found M correlated metrics." N is the number of time series analysed. M is the number
  of time series kept.
- A run returns at most 1,000 time series. When the result reaches that limit, the bar adds
  "(from the top ... time series)" to the headline.
- The slider between **Show less** and **Show more** sets how many metrics are kept. The count and the dashboard
  follow it. Each new run resets the slider.
- Charts with no kept metric are hidden. Every remaining chart shows only its kept dimensions, instances and nodes.
- **Clear results** (icon) removes the result and keeps Metric Correlations on. The **x** (**Close**) turns Metric
  Correlations off and clears the window.
- Use thumbs up or thumbs down (tooltip "Give us your feedback! Was it useful?") to say whether the result helped.

How to read the kept metrics:

- A metric that changed can be the cause or an effect. Treat the kept metrics as leads and confirm them in the data.
- A stopped service shows gaps, not changes. Look for the gap and for what depends on that service. See
  [How to read the evidence](/docs/ml-ai/root-cause-analysis.md#how-to-read-the-evidence).

<!-- SCREENSHOT: Correlation bar after a run: "Analysed ... and found ... correlated metrics", the Show less / Show more slider, AI Analysis and the feedback thumbs -->

## Scope

- **Nodes**: the nodes selected in the dashboard's [node filter](/docs/dashboards-and-charts/node-filter.md); on a
  single-node dashboard, that node. Nodes your plan does not allow you to view are left out.
- **Metrics**: every context of those nodes.
- **Result size**: up to 1,000 time series per run. To see past that limit, select fewer nodes in the node filter and
  run it again.
- **Where it runs**: on the Agents and Parents that hold the data. Netdata Cloud sends the query to them and merges the
  answers. No setting enables it: every Agent offers it.

## AI Analysis on the same window

The Correlation bar has an **AI Analysis** button, tooltip "Analyze all data in the blast radius with AI", both before
and after a run. It needs a highlighted window. It collects the
[evidence package](/docs/ml-ai/root-cause-analysis.md#5-the-evidence-package) for the highlighted window and the nodes
in view, across all their contexts, using the **Method** selected in the bar. While it collects, a window titled
"Querying your data" shows the progress per node; if some nodes fail, it offers **Retry Failed** and
**Continue Partial**. It then opens a Netdata AI conversation with that evidence, titled "Anomaly analysis" followed by
the Room and the window. You can continue it with your own questions.

**AI Analysis** is available in Spaces on a paid plan. Elsewhere it is disabled with the tooltip "AI analysis is not
available in this space". For cost, see [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md#cost).

The [AI SRE](/docs/netdata-ai/ai-sre.md) starts the same analysis automatically.

## Tips

- Start with all nodes. If the kept charts point to a few nodes, group those charts by node, select only those nodes
  in the node filter and run it again.
- Run it twice on the same window, once with **Metrics** and once with **Anomaly Rate**. Metrics high in both lists
  are strong leads.
- When you do not know when the problem started, start in the Anomalies tab. Its Findings point to the windows to
  look at. See [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md).

## Related pages

- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md): the method and the scoring engine.
- [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md): the Anomalies tab; **Find Changes** ranks changes the same way.
- [Netdata MCP](/docs/netdata-ai/mcp/README.md): `find_correlated_metrics` gives AI assistants the same ranking.
- [Chart annotations](/docs/dashboards-and-charts/chart-annotations.md): run Metric Correlations from an annotation.
- [Machine Learning Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md): where anomaly rates
  come from.
