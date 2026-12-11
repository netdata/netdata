# Infrastructure Summary

The Infrastructure Summary report tells you how healthy a set of nodes was over the last 24 hours, 48 hours, 7 days
or month, which alerts mattered, and what to do first. You pick the period and the nodes of the current room. Netdata
AI reads their alerts and key resource metrics and writes a report with health status, an overview of your nodes and
services, alerts, performance metrics and action items.

## When to use it

- **Monday morning meetings**: an overview of the problems of the last week and how they affect your services.
- **After an incident**: an executive summary of the period for leadership and stakeholders.
- **Shift or weekly handoff**: one report on the state of the nodes, the alerts that fired and the action items.
- **Before planned work**: a record of how the nodes behave before the change.

Pick a different tool when the question is narrower:

| Your question | Use |
|---|---|
| What changed after a deploy or a configuration change? | The Change Impact report in [AI Insights](/docs/ml-ai/ai-insights.md) |
| Which metrics were most anomalous, when, and the likely causes? | [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md) |
| A question of your own, asked as a report | [Investigations](/docs/netdata-ai/investigations/index.md) |
| A question about the current room, answered in chat | A [conversation](/docs/netdata-ai/conversations.md) |

## Generate the report

1. Open the room that holds the nodes you want in the report.
2. Open the **Troubleshoot** menu, then **AI Insights**.
3. Select the **Infrastructure Summary** card.
4. In "Summarize activity for", choose the period: **Last 24 hours**, **Last 48 hours**, **Last 7 days** or
   **Last month** (30 days). The period always ends now.
5. In "across nodes", choose the nodes. The list holds the nodes of the current room by hostname, with search. Tick
   **Select all** for every node, or pick hostnames one by one. The selection applies when the menu closes. The closed
   field then shows the first hostname and "and N more".
6. Select **Generate**.

Both fields open empty. The nodes field shows "Select..." and unlocks once a period is set. Until both are filled, the
**Generate** button shows "To generate the report, fill in: Interval, Selected Nodes."

The report takes about two minutes. It appears in the **AI Insights** sidebar, and Netdata emails it to you when it
is ready.

<!-- SCREENSHOT: Infrastructure Summary form with "Summarize activity for" and "across nodes" filled in, and the Schedule and Generate buttons -->

## What the report reads

- The selected nodes, with their services and clusters.
- Alerts: their distribution by severity, the most frequent alert types, and the critical alerts still active.
- CPU, memory, disk and network I/O across the selected nodes.
- Anomaly rates, logs and live read-only node state, which the AI can also query.
- Your Infrastructure Knowledge, read-only.
- On scheduled runs, the AI can read the previous report of the same schedule.

Deploys, configuration changes, tickets and pull requests are read by the Change Impact report.

## What you get

The report opens with "Executive Summary": a one-line verdict, the 3-5 most important findings and their
impact. The sections that follow:

| Section | What it covers |
|---|---|
| Health Status | The overall health of the selected nodes over the period |
| Infrastructure Overview | The nodes, services and clusters in scope |
| Alerts | Distribution by severity, the most frequent types, the active critical alerts |
| Performance Metrics | CPU, memory, disk and network I/O across the nodes |
| Action Items | The most important actions, based on the findings |

Section headings are written as findings. Sections with nothing to report are left out. The report closes with the
action items, each naming what to do, where and why. Where the report names a root cause, it grades it **Confirmed**,
**Likely**, **Possible** or **Unknown**.

Use **Download** for a PDF, **Share** to email it to members of the room, or **Add to conversation** to ask about it.
See [AI Insights](/docs/ml-ai/ai-insights.md).

<!-- SCREENSHOT: a generated Infrastructure Summary report showing the Executive Summary and the first sections -->

## Reading the result

- The period ends when the report runs. A report generated at 09:00 with **Last 7 days** covers the seven days up to
  09:00.
- The report name starts with the date and time of the run (UTC), then "infra summary", the period, and the number of
  nodes or "all-nodes".
- Each report covers the selected nodes of one room. For nodes in another room, open that room and generate a new
  report.

## Schedule it

Select **Schedule** instead of **Generate** to run the report on a schedule; the default is weekly. Each scheduled run
can also read the previous report of the same schedule. See [Scheduled
Reports](/docs/netdata-ai/insights/scheduled-reports.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

Insights reports are AI Investigations. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md): all report types, statuses, email, download and sharing.
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md): run this report on a schedule.
- [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md): the most anomalous metrics and their likely causes.
- [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md): bottlenecks in the current
  workloads.
- [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md): when resources will reach their limits.
