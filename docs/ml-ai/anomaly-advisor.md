# Anomaly Advisor

Anomaly Advisor finds the moments when your infrastructure behaved abnormally, shows which nodes and which areas of each system were affected, and ranks the metrics that explain what happened. You do not need to know when the problem started or where to look.

In Netdata Cloud, Anomaly Advisor is the **Anomalies** tab, under **Troubleshoot** in the menu. Anomaly Advisor is the name of the feature and Anomalies is the name of its tab. The tab exists for a Room and for a single node.

This page describes the screen. For the method behind it, see [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).

<!-- SCREENSHOT: the Anomalies tab with the chart, the findings, the two lists and the analysis toolbar -->

## The workflow

1. Open the **Anomalies** tab and set the time range you want to examine.
2. Netdata analyzes the range and lists the **Findings**: the periods when nodes had an unusual number of anomalous metrics.
3. Click a finding, or highlight a window on the chart yourself. The window becomes the timeframe of the analysis.
4. Review **Affected Nodes** and **Affected Areas**, and change the selection if you need to.
5. In **Blast Radius Analysis**, run **Anomaly Analysis** or **Find Changes** to get the ranked metrics (the suspects), or click **Ask AI** to let Netdata AI analyze the window.

The tab works on a fixed time range. If the dashboard is playing when you open the tab, Netdata pauses it first.

## Findings

A finding is a period in which one or more nodes had many metrics anomalous at the same time.

Netdata discovers findings by itself, over the visible time range, for all the nodes in scope. It reads two signals per node:

- the number of metrics that are anomalous at the same time (`anomaly_detection.dimensions`),
- the periods flagged by the node anomaly detector of the Agent (`anomaly_detection.detector_events`).

The list header shows `Findings · N`, where N is the number of findings. Each finding shows its rank, its timing label, its time range, the number of nodes involved and a small trend of the anomaly count. Its tooltip adds the peak number of anomalous metrics, the length of the window, the number of nodes flagged by Netdata ML and whether the timing was refined.

<!-- SCREENSHOT: findings list with the chart -->

### Ranking

Findings are ordered by a score that combines:

- the peak number of anomalous metrics,
- how far the peak is above the baseline of the node,
- whether the node anomaly detector also flagged the period,
- the number of nodes involved,
- how long the activity lasted.

The order tells you where to look first. It is not a probability that an incident happened.

### Refinement and More

Netdata refines the first ten findings with narrower queries, to get a more precise timing. The window of a finding stays as it was first found, so your selection does not move while the refinement runs. If a window is already highlighted, Netdata skips this refinement.

Click **More · next 10 timeframes** to add the next ten findings. Netdata does not scan the infrastructure again. It refines these ten with narrower queries, the same way as the first ten.

When no finding qualifies, the list says: "No exceptional events detected in available samples. Missing data is not treated as zero; this is not a health verdict."

### Selecting a finding

Click a finding to select it. Its window is highlighted on the chart and on the rest of the dashboard, and its nodes are selected in Affected Nodes. Click the same finding again to clear the selection.

## How a finding is detected

This is the rule Netdata uses by default today.

1. **Each node has its own baseline.** The baseline is the median number of concurrently anomalous metrics of the node over the visible time range. It is never lower than 15.
2. **An event starts at twice the baseline.** A node has an event when its number of concurrently anomalous metrics reaches at least 2 times its baseline. Because the baseline is at least 15, an event needs at least 30 metrics anomalous at the same time.
3. **The node anomaly detector counts independently.** A period that the Agent's node anomaly detector flagged is an event too, even when the count data is not available. With the default Agent settings, the detector flags a node when its anomaly rate, averaged over 5 minutes, is 1% or more.
4. **Missing samples end an event.** They are never treated as zero.
5. **Events of different nodes become one finding** when they start close to each other or overlap in time.

Because the baseline is the median of the visible time range, a node that is anomalous for most of that range has a high baseline. To see when such activity started, widen the time range.

## Timing labels

Every finding has a label that describes the timing of its nodes. A step is the time resolution of the data the finding was computed from.

| Label | Meaning |
|:------|:--------|
| **Single-node anomaly** | One node only. |
| **Coincident node anomalies** | Several nodes turned anomalous together: they started within one step of each other, every node's event lasts at least two steps, and all of them overlap for at least half of the shortest event. |
| **Possible cross-node cascade** | Several nodes turned anomalous one after the other: the first and the last node started at least two steps apart, the peaks follow the same order as the starts, the peak of the last node begins after the peak of the first node ends, and each node starts no later than one step after the previous node ends. |
| **Cross-node anomalies · timing unresolved** | Several nodes, and the timing fits neither of the two patterns above. |

The labels describe the order of events. They do not establish what caused what. A cascade is labeled "possible" for this reason.

## The chart

The chart is titled **Nodes Anomalies Over Time** and draws one line per node. It has two measures:

- **Count**: the number of metrics of each node that were anomalous at the same time. Use it to see how large an event was.
- **Rate %**: the percentage of the metrics of each node that were anomalous (`anomaly_detection.anomaly_rate`). Use it to compare nodes of different sizes.

The first nine findings of the visible range appear as markers above the chart. Pan, zoom and highlight work as on any Netdata chart and stay synchronized with the rest of the dashboard.

**Refresh** runs the discovery again. While it runs, **Stop** cancels it.

### Previews

Previews let you look at something without changing your selection.

- **Hover a finding or a node.** After a short moment the chart shows that finding or that node's events. The lists and the analysis toolbar keep your selection.
- **Preview a node.** Click the eye button of a node. The chart shows only that node, marked "Viewing node", and Affected Areas shows the contexts of that node, read-only. The analysis buttons are disabled during the preview. Click the eye again, close the "Viewing node" mark, or press Esc to exit.

A node without anomaly data in the charted range cannot be previewed. Its eye button says "No anomaly data for this node".

## Affected Nodes and Affected Areas

The two lists show what was affected in the selected timeframe and set the scope of the analysis.

<!-- SCREENSHOT: Affected Nodes and Affected Areas lists -->

### Affected Nodes

| Column | Meaning |
|:-------|:--------|
| **Peak** | The highest number of concurrently anomalous metrics of the node in the selected timeframe. |
| **Avg** | The average of the anomaly counts across the selected timeframe, where each point of the chart holds the highest count of its interval. It is not the average per-second anomaly count. |
| **Findings** | In how many findings of the visible range the node takes part. |

### Affected Areas

Areas group the contexts of the selected nodes in the same sections as the Metrics tab. Open an area to see its contexts.

| Column | Meaning |
|:-------|:--------|
| **Peak %** | The highest anomalous percentage in the selected timeframe, across the selected nodes. |
| **Avg %** | The average anomalous percentage of the contexts over the selected timeframe. |
| **Anomalous** | How many contexts of the area were anomalous, out of all its contexts. |

The percentages come from `anomaly_detection.context_anomaly_rate`: the share of the metrics of a context that are anomalous at one moment. A peak of 100% can be one metric, at one moment, on one node. Read Peak % together with Avg %.

### Selection

Netdata selects for you:

- up to 20 nodes that have a detected event overlapping the selected timeframe, strongest peak first,
- up to 500 contexts that have anomalies in the selected timeframe.

You can change both selections with the checkboxes, or with the **Select** menu: **Select top 20** for nodes or **Select top 500** for contexts (shown when the list is longer), **Select all** and **Clear**. Selections you make by hand have no limit. Nodes without a detected event stay available for manual selection.

These selections are local to the Anomalies tab. They do not change the node filter of the dashboard.

## Blast Radius Analysis

The **Blast Radius Analysis** toolbar shows the selected timeframe and the number of selected nodes and contexts, and starts the analysis. It has three actions.

<!-- SCREENSHOT: Blast Radius Analysis toolbar -->

### Anomaly Analysis

Ranks the metrics of the selected nodes and areas by their anomaly rate in the selected timeframe. It answers: what was abnormal?

### Find Changes

Compares the selected timeframe with the baseline period just before it, and ranks the metrics of the selected nodes and areas by how differently they behaved. It answers: what changed, anomalous or not?

Choose the method with the **KS2 | Volume** switch next to the button:

- **KS2** (the default) compares how each metric moves from point to point in the timeframe against the baseline. It catches spikes and erratic behavior even when the average stays the same.
- **Volume** compares the average of each metric in the timeframe against the baseline, weighted by the share of samples that stayed above or below it. It catches metrics that went up or down.

The length of the baseline depends on the length of the selected timeframe:

| Selected timeframe | Baseline, just before it |
|:-------------------|:-------------------------|
| Shorter than 1 hour | 4 times the timeframe |
| From 1 hour to less than 6 hours | 2 times the timeframe |
| 6 hours or longer | Equal to the timeframe |

### Ask AI

Collects the evidence for the selected timeframe and nodes and hands it to Netdata AI. See [What Ask AI does](#what-ask-ai-does) below.

Ask AI is available in Spaces on a paid plan. In other Spaces the button is disabled and shows "AI analysis is not available in this space".

### Rules that apply to the analysis

- Anomaly Analysis and Find Changes need at least one selected node and one selected area.
- Both use exactly the selected timeframe and return up to 1,000 metrics, in one ranking across all the selected nodes.
- While an analysis runs, the toolbar shows its progress and **Cancel analysis**.
- If a query across many nodes times out, Netdata queries the nodes one by one. When some nodes fail, the result is marked as partial.
- When a button is disabled, its tooltip gives the reason, for example "Select at least one node" or "Select at least one area".

## Suspects

Every successful Anomaly Analysis or Find Changes opens a **Suspects** tab with the ranked metrics.

<!-- SCREENSHOT: Suspects tab with the ranked metrics -->

- **Title.** The method (Anomaly rate, KS2 or Volume), the analyzed timeframe and the number of nodes.
- **Facts.** The number of results, nodes and contexts of the analysis.
- **Ranking.** The tab states it itself: "Strongest raw scores first. Ranked leads, not a diagnosis. An unusual metric may be a cause or an effect."
- **Views.** **Global ranking** lists all metrics in one order. **Group by area** groups them by area.
- **Each suspect** is a chart of one metric over the analyzed timeframe, with its node, area, context, dimension and score.
- **Limited to 1,000** appears when the result reached the limit. Narrow the nodes or the areas to go deeper.
- **Edit nodes & contexts** returns to the selection, so you can change it and run the analysis again.
- **Ask AI** starts the AI analysis for the same timeframe and nodes.

If you change the selection after an analysis, the result stays visible with the notice "Selection changed. Run analysis again to replace these results."

Suspects tabs are kept in "Recently visited", so you can return to an earlier analysis or compare two of them. Netdata keeps the results of the 20 most recent analyses in memory. Opening an older tab, or reloading the page, runs its analysis again with the same timeframe, nodes, contexts and method.

## What Ask AI does

**Ask AI** collects an evidence package for the selected timeframe and nodes, and then starts an AI conversation with it. Netdata AI starts from the evidence.

### What is collected

A window titled "Querying your data" shows the progress per node.

- **For each selected node, two rankings across all its contexts**: up to 1,000 metrics that changed the most against the baseline (with the selected KS2 or Volume method), and up to 1,000 metrics with the highest anomaly rate. The selection in Affected Areas does not limit this collection.
- **Definitions and labels** for the contexts and instances that appear in the rankings.
- **A timeline per node**: the number of concurrently anomalous metrics in 12 slices. One slice is before the timeframe, ten are inside it and one is after it.

If some nodes cannot be queried, you choose between **Retry Failed**, **Continue Partial** and **Cancel**.

### The size limit

The evidence package is limited to 250,000 bytes. It always keeps the 50 strongest entries of each ranking, or all of them when there are fewer, and then extends both rankings as far as the space allows. Only the nodes, contexts and instances that the kept entries refer to are included.

### What the analysis contains

The conversation opens with the title "Anomaly analysis", the Room and the timeframe. The evidence package is attached to the first message, collapsed. Netdata AI is asked to report:

- `TL;DR`: the key points.
- `Root Cause`: only when it is confident about it.
- `Timeline`: the chain of events, if one was found.
- `Working Theories`: what may be wrong.
- `Blast Radius`: the systems, containers, applications and services affected.
- `What the data say`: a short description of the evidence.
- `Unknowns`: what would help to identify the cause better.
- `Next Steps`: what to investigate next.

Netdata AI adapts these sections to the incident. It keeps facts apart from inference and can use its tools to check its strongest theories against your data. You can continue the conversation with your own questions.

For what Ask AI costs, see [Cost](/docs/ml-ai/root-cause-analysis.md#cost).

## How to read the results

- **Start at the top.** The root cause is usually among the top 30 to 50 ranked metrics.
- **Rankings are leads.** A metric at the top may be the cause or an effect of the cause. Confirm in the data before you act.
- **Timing labels describe order.** They do not prove that one node caused the problem of another.
- **A stopped service shows gaps, not anomalies.** A process that crashed sends no data. Look for the gap in its metrics and for the anomalies of what depends on it.
- **Behavior seen in the last days is normal to the models.** The models of a metric cover about 54 hours. A condition that has lasted that long is part of the normal picture. For such conditions read the metric values and the alerts.
- **Finding windows are coarse.** The window of a finding is not the exact duration of an incident. Highlight a narrower window on the chart when you need precision.
- **An empty list is not a health verdict.** It means that no node crossed the detection rule in the visible range.

## Tips

- Start with a wide time range and let the findings point to the windows that matter. Then narrow the range.
- Use **Count** to see the size of an event and **Rate %** to compare nodes of different sizes.
- Preview a node with the eye button to see which areas it contributes before you select it.
- Run **Anomaly Analysis** first and **Find Changes** second. Metrics that are high in both lists are strong leads.
- Use **Volume** for sparse metrics and for metrics that switched on or off. Use **KS2** for the rest.
- When a result says **Limited to 1,000**, select fewer nodes or fewer areas and run it again.
- Suspects tabs stay in "Recently visited". Use them to compare the analysis of a problem period with the analysis of a normal one.

## Related pages

- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md): the method, the evidence package and the other ways to reach the scoring engine.
- [Machine Learning Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md): how the anomaly verdicts are produced.
- [Metric Correlations](/docs/metric-correlations.md): the same change ranking, started from any chart.
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md): start from an alert.
