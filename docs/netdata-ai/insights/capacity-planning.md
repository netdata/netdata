# Capacity Planning

The Capacity Planning report tells you which resources on your nodes will run out within the next 3 months to 2 years,
when each one crosses its limit, and where usage can be reduced, rebalanced or right-sized. You pick the forecast
period, the resource types and the nodes of the current room; the report projects their utilization forward from the
history those nodes hold.

## When to use it

- You are preparing a quarterly or yearly plan and need the dates when disk, memory, CPU or network reach their limits.
- A disk or memory trend looks steep and you want to know how many weeks of headroom are left.
- You want the list of resources that will approach or exceed their limits within the next 6 months.
- You are looking for nodes where usage can be reduced, rebalanced or right-sized.
- You want a monthly capacity review, where each run can compare with the previous one.

| Use instead | When |
|---|---|
| A custom [Investigation](/docs/netdata-ai/investigations/index.md) | The question names a date or event ("through Black Friday") or a single node and threshold. |
| [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md) | You want to find bottlenecks in how the current workloads run. |
| A [conversation](/docs/netdata-ai/conversations.md) | You want to explore current usage interactively. |

## Generate the report

1. Open the room that holds the nodes, then the **Troubleshoot** menu, then **AI Insights**.
2. Select the **Capacity Planning** card.
3. The form reads as one sentence. The fields open empty ("Select..."), and each one unlocks once the field before it
   has a value.
   - "Forecast capacity over": **3 months**, **6 months**, **1 year** or **2 years**. One choice. This sets how far the
     report projects; the history it projects from is all the history the selected nodes hold.
   - "for": **Select all**, **Compute**, **Storage**, **Network**, **Database**. Several choices. **Select all** covers
     CPU, memory, disk and network. The closed field shows the first label and "and N more", for example "Compute and
     3 more".
   - "using nodes": **Select all** or the hostnames of the current room's nodes, with a search box. Several choices,
     applied when the menu closes. Each report covers one room.
4. Select **Generate**. While a field is still empty, the button's tooltip lists it: "To generate the report, fill
   in: Forecast Period, Resource Types, Selected Nodes."
5. The report takes about two minutes. It appears in the **AI Insights** sidebar, and you are notified and emailed
   when it is ready.

<!-- SCREENSHOT: Capacity Planning form filled in: "Forecast capacity over" 1 year, "for" Compute and 3 more, "using nodes" with two hostnames, Schedule and Generate buttons -->

## What the report reads

- The current state of each node: disk used and available on `/`, RAM used against total, CPU pressure and network.
- Forecasts from the Netdata forecast service, which selects the forecasting algorithm automatically.
- Anomaly rates, alerts, metrics, processes and containers, services and logs, gathered by specialist agents as the
  report needs them.
- Netdata documentation and the Space's Infrastructure Knowledge.
- On scheduled runs, the AI can read the previous report of the same schedule, to compare and track trends.

Deploys and configuration changes are covered by the Change Impact report in [AI Insights](/docs/ml-ai/ai-insights.md);
budgets and prices stay in your own planning, which the report feeds with crossing dates and headroom.

## What you get

The report opens with "Executive Summary": a one-line verdict, 3 to 5 findings and the outlook. The sections that follow
cover:

| Section | What it holds |
|---|---|
| Current utilization | Baseline usage across the selected nodes. |
| Growth trajectory | Direction and rate of growth for the resources that matter most. |
| Forecasted needs | Utilization at the end of the forecast period, with the dates each threshold is crossed. |
| Bottlenecks | Resources approaching or exceeding their limits within the forecast period. |
| Optimization opportunities | Where usage can be reduced, rebalanced or right-sized. |
| Recommendations or Next Steps | The top 3 to 5 actions: what to do, where and why. |

Headings are written as findings, related areas may be merged, and sections with nothing to report are left out.

<!-- SCREENSHOT: a Capacity Planning report showing the Executive Summary and a Forecasted needs section with Model-confirmed and Extrapolated labels -->

## Reading the result

Every projection carries one of two labels:

- **Model-confirmed**: the value comes from the forecast service, inside the window its model covers. The window is at
  most as long as the history the nodes hold: with about 30 days of history, the model forecasts about 30 days ahead.
  Use these dates for near-term actions such as expanding a volume or moving a workload.
- **Extrapolated**: a linear projection from the observed trend, beyond the model's window. Use it for direction and
  order of magnitude in longer-range plans; a monthly schedule shows how it moves from run to run. On a 1-year or
  2-year period, the part beyond the nodes' history is Extrapolated.

Capacity statements show their basis, for example used / (used + available) for a disk. High usage with a flat trend
is reported as tight headroom. "Critical" or "urgent" means a limit is crossed inside the forecast period, or usage is
already above about 95%.

For a broad selection, the forecast goes first to the nodes and resources with the highest measured risk: disk
exhaustion, then the memory ceiling, sustained CPU pressure and network. Nodes whose usage is growing get the
projections.

## Schedule it

Select **Schedule** instead of **Generate** to run the report on a recurrence; the default is monthly. Each scheduled
run can read the previous one, so the report can track how the outlook changes. See
[Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

Insights reports are AI Investigations. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md): all report types, roles, email, download and sharing.
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md): run this report on a recurrence.
- [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md): bottlenecks in the current
  workloads.
- [Investigations](/docs/netdata-ai/investigations/index.md): ask a free-text capacity question for a date or event.
