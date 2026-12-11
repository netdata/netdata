# Anomaly Analysis

The Anomaly Analysis report finds the metrics that behaved most abnormally on the nodes you select, shows when they
happened, and gives the likely root causes with evidence and a confidence level. It covers a recent period that ends
when the report runs: the last 6 hours, 12 hours, 24 hours or 7 days. [AI Insights](/docs/ml-ai/ai-insights.md)
describes what all reports share: email, download, sharing and statuses.

## When to use it

- After an incident, to get a written account of which metrics went abnormal, when, and why.
- For a regular review of unusual behavior across a group of nodes, sent by email on a schedule.
- To check one area, such as Disk or Network, across many nodes at once.
- To hand a colleague or a manager a document with the findings and the next steps.

The Anomalies tab has its own button labelled **Anomaly Analysis**. That button ranks metrics by anomaly rate on
screen, without AI. This page is about the AI Insights report of the same name.

| Use | When you want |
|---|---|
| The [Anomalies tab](/docs/ml-ai/anomaly-advisor.md), under **Troubleshoot** | To rank metrics yourself on any time window, on screen, without AI. **Findings** marks periods with many anomalous metrics, **Anomaly Analysis** ranks metrics by anomaly rate, and **Find Changes** ranks them by how much they changed against a baseline. |
| **Ask AI** in the Anomalies tab | An AI conversation about a Finding or a window you highlighted, where you keep asking questions. |
| An [Investigation](/docs/netdata-ai/investigations/index.md) | A multi-agent investigation of a question you write, or of an alert (**Ask AI** on the alert). It also produces a report kept in AI Insights, and a custom investigation can read your change sources through MCP Connections. |
| The Anomaly Analysis report | A written report on a recent rolling period, kept in AI Insights, sent by email, and schedulable. |

## Generate the report

1. Open the **Troubleshoot** menu, then **AI Insights**.
2. Choose the **Anomaly Analysis** card.
3. Fill in the form. It reads as one sentence, left to right. The fields open empty, and each field unlocks once the
   one before it has a value.
   - "Analyze anomalies for": the period. Choose **Last 6 hours**, **Last 12 hours**, **Last 24 hours** or
     **Last 7 days**. The period always ends when the report runs.
   - "in": the metric categories. Choose any of **CPU**, **Memory**, **Disk**, **Network** and **Applications**, or
     **Select all**. Choosing fewer than all tells the AI to focus on those categories.
   - "across nodes": the nodes of the current room, by hostname. Use the search box, or **Select all**.
   - A closed field shows the first choice and how many more, for example "CPU and 4 more".
4. Select **Generate**. Until every field has a value, the button is disabled and its tooltip names the missing
   fields, for example "To generate the report, fill in: Interval, Metric Categories, Selected Nodes."
5. The report takes about two minutes. It appears in the AI Insights sidebar, a notification tells you it is
   ready, and a copy is emailed to you.

<!-- SCREENSHOT: the form "Analyze anomalies for" / "in" / "across nodes" with Schedule and Generate -->

## What the report reads

- The selected nodes of the room.
- Alerts raised on those nodes and their transitions.
- The contexts with the highest anomaly rates, and each node's anomaly rate over time.
- Metric data, with the anomaly rate of every point.
- Logs, and read-only snapshots of live node state such as processes, systemd services and mount points, which are
  also available to the AI during the run.
- The Space's Infrastructure Knowledge.
- On scheduled runs, the AI can read the previous report of the same schedule.

Deploys, releases and configuration changes are covered by the Change Impact report in
[AI Insights](/docs/ml-ai/ai-insights.md); the "what changed" ranking of any window is **Find Changes** in the
[Anomalies tab](/docs/ml-ai/anomaly-advisor.md).

## What you get

The report opens with "Executive Summary": a one-line verdict, the key findings, and the impact or outlook. The
sections that follow cover these areas:

| Area | What it contains |
|---|---|
| Anomaly overview | The anomalies detected across the nodes and how they spread across metric categories. |
| High anomaly metrics | The 5-10 metrics with the highest anomaly rates: name, category, rate, and how each deviates from normal. |
| Temporal patterns | When anomalies occurred, recurring windows, and groups of anomalies that move together. |
| Root cause analysis | The potential root causes of the most significant anomalies, with evidence, each graded **Confirmed**, **Likely**, **Possible** or **Unknown**. |
| Recommendations | The top 3-5 actions, each with what to do, where, and why. |

Headings in the delivered report state the finding itself, not the area names above. Areas with no data are left
out. The report can include tables, live Netdata charts (**Open in Metrics**), timelines, heatmaps and log views.

<!-- SCREENSHOT: a delivered Anomaly Analysis report with the Executive Summary and a live chart -->

## Reading the result

- The period ends at run time. To cover an incident from two days ago, choose **Last 7 days**; the report then covers
  the whole week.
- The categories you choose guide the AI; it picks the metrics within them.
- Anomaly rates come from the machine learning anomaly detection that runs on the Netdata Agents. The method is on
  [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).
- Times in the report use the time zone of the browser that requested it.

## Schedule it

Select **Schedule** next to **Generate** to run the report on a recurrence, weekly by default, with its own recipient
list. See [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

Insights reports are AI Investigations. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md): all report types, and what every report shares.
- [Anomalies tab](/docs/ml-ai/anomaly-advisor.md): Findings, metric ranking, and Ask AI on a window.
- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md): how Netdata finds the evidence.
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md): recurring reports by email.
