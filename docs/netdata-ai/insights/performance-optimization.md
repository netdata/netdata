# Performance Optimization

The Performance Optimization report shows where the nodes you choose hit bottlenecks and which resources are over- or
under-used, then recommends what to change first. It covers a period that ends when the report runs: the last 24 hours,
7 days, month or quarter. You pick the nodes of a room and the focus areas: application, database, network, storage and
compute.

## When to use it

- You run a regular performance review and want the bottlenecks across a set of nodes ranked by severity.
- A service feels slow and you want to know which resource is the constraint and why.
- You suspect some resources are saturated while others sit idle, and you want both lists before you resize anything.
- You need a short list of specific, actionable improvements to turn into tickets with clear owners.
- You want to concentrate on one layer, such as the database or the network, over the last day to quarter.

Use another tool for these questions:

| You want to | Use |
|---|---|
| Know whether a specific deploy or configuration change made performance worse, better or no different | The Change Impact report, in [AI Insights](/docs/ml-ai/ai-insights.md) |
| Ask a question in your own words, such as "Analyze container resource limits vs actual usage" | [Investigations](/docs/netdata-ai/investigations/index.md) |
| Explore what you see in a back-and-forth with the AI | A [conversation](/docs/netdata-ai/conversations.md) |

## Generate the report

1. Open the room that holds the nodes. The report covers nodes of this room.
2. Open the **Troubleshoot** menu, then **AI Insights**.
3. Select the **Performance Optimization** card.
4. "Analyze performance for" (the Interval field): pick **Last 24 hours**, **Last 7 days**, **Last month** (30 days) or
   **Last quarter** (90 days). The period ends when the report runs.
5. "focusing on" (the Focus Areas field): tick **Select all**, or any of **Application**, **Database**, **Network**,
   **Storage** and **Compute**. When you pick specific areas, the AI concentrates on them.
6. "using nodes" (the Selected Nodes field): tick **Select all**, or search and tick hostnames.
7. Select **Generate**. To run the report on a schedule instead, select **Schedule**.

Each field opens empty with "Select...", and each one unlocks after the one before it has a value. In the multi-select
fields, your choice applies when the menu closes; the closed field shows the first label and "and N more". Until every
field is filled, **Generate** stays disabled and its tooltip reads "To generate the report, fill in: Interval, Focus
Areas, Selected Nodes."

The report takes about two minutes. It appears in the **AI Insights** sidebar, and you receive it by email. Its name
carries the time it ran, the interval, the focus areas and the number of nodes.

<!-- SCREENSHOT: the Performance Optimization form with all three fields filled in -->

## What the report reads

- The nodes you selected and the services running on them.
- Performance-related alerts on those nodes.
- Performance metrics for each focus area: for every area you chose, the AI searches the nodes' metrics and reads their
  data and metadata.
- Anomaly rates, alert transitions, logs and live read-only node state (processes, containers and VMs, systemd services,
  mount points, block devices, network interfaces, sensors), which are also available to the AI during the run.
- Infrastructure Knowledge, read-only.
- On scheduled runs, the AI can read the previous report of the same schedule.

To bring deploys and configuration changes into the analysis, use the Change Impact report or an
[Investigation](/docs/netdata-ai/investigations/index.md): both read them from MCP Connections.

## What you get

The report opens with "Executive Summary": a verdict line, three to five key findings and their impact. The sections
follow:

| Section | What it covers |
|---|---|
| Performance Overview | System performance across the selected nodes and services |
| Bottleneck Analysis | Bottlenecks ordered by severity, with their impact and root causes |
| Resource Utilization | Utilization across components, naming the over- and under-utilized resources |
| Optimization Recommendations | The top three to five specific, actionable improvements: what to change, where and why |

Section headings are written as findings. Sections with nothing to report are left out. Each root cause is graded
"Confirmed", "Likely", "Possible" or "Unknown".

<!-- SCREENSHOT: a Performance Optimization report showing the Executive Summary -->

## Reading the result

- Recommendations name a configuration key, file or command when the AI read it during the run; otherwise
  they name the outcome to reach.
- To cover a deploy, run the report after the deploy with a period that includes it. For a before-and-after comparison
  of the change, use the Change Impact report.

Download, sharing, follow-up conversations and the other actions every report has are described in
[AI Insights](/docs/ml-ai/ai-insights.md).

## Schedule it

Select **Schedule** on the form to run the report on a recurring basis; the default is monthly. A scheduled run can
read the previous run's report. See [Scheduled
Reports](/docs/netdata-ai/insights/scheduled-reports.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

Insights reports are AI Investigations. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md): what all reports share, and the other report types.
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md): run reports on a recurring schedule.
- [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md): when resources will reach their limits.
- [Conversations](/docs/netdata-ai/conversations.md): ask the AI follow-up questions about what you see.
- [Investigations](/docs/netdata-ai/investigations/index.md): ask your own question and get a report.
