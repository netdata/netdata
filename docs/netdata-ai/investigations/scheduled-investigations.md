# Scheduled Investigations

A scheduled investigation runs the same investigation prompt on a recurring schedule. Each run answers it for the
latest period, and is kept in **AI Insights** and emailed to the recipients you choose.

## When to use one

- A weekly health review of the services your team owns, in your own words.
- A daily check of a critical path, such as checkout or the payments API, before the team starts work.
- A monthly review of a workload group, such as your Kubernetes workloads or your database nodes.
- A recurring question that combines Netdata data with the change sources connected through MCP Connections.

## Schedule an investigation

1. Open the **Troubleshoot** menu, then **AI Insights**, and click **New Investigation**.
2. Type the prompt. Name the services or nodes and a relative period. To use change sources, select up to 5 MCP
   Connections below the text box; the selection is stored with the schedule and used on every run.
3. Click **Schedule** inside the text box. It becomes active once the text box has text.
4. Fill the **Schedule Report** dialog and click **Schedule**. The control now shows **Scheduled**.
5. Send the prompt with Enter or the send button. Sending creates the schedule instead of a one-off report.
6. Answer any clarifying questions. The message "You have successfully created a scheduled report." confirms the
   schedule.

For the fields of the **Schedule Report** dialog, recurrence and recipients, see
[Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md). For investigations, the dialog starts on a monthly
recurrence.

<!-- SCREENSHOT: Start a New Investigation form with a prompt typed and the Schedule control inside the text box -->

## What is different from a scheduled report

- **The prompt is checked when you create the schedule.** If the request is unclear, Netdata asks one to four clarifying
  questions before it creates the schedule, and the text box shows "Type your answer". A request outside what
  investigations do comes back with a reason. Every run uses the validated request.
- **The prompt sets the scope and the period.** The investigation covers the room it is created in. Name the services
  or nodes and a relative period such as "the last 7 days", so each run covers its own window.
- **Schedules are for investigations you write.** An Alert Investigation starts from an alert, with **Ask AI**.

## Write a prompt that works on every run

- Name the services, nodes or workloads to cover.
- Write a relative period: "the last 24 hours", "the last 7 days", "since the previous run". Without one, Netdata
  picks a period for you.
- List the sections you want in the report, in the order you want them.
- Ask what changed since the previous run. A scheduled run can read the previous run's report.

Weekly:

```text
Summarize the health of the checkout, payments and inventory services for the last 7 days.
List the alerts raised, error rate and latency changes, and the likely cause of each.
Say what changed since the previous run.
```

Daily:

```text
Review the last 24 hours on the PostgreSQL nodes db-primary-1, db-replica-1 and db-replica-2.
Report replication lag, slow queries and connection saturation, with the time each started.
```

Monthly:

```text
Review resource usage of the Kubernetes workloads in the shop and payments namespaces for the last 30 days.
List over-provisioned and under-provisioned deployments and what to change on each.
```

## Manage the schedule

Each schedule appears in **AI Insights** as one entry, with its runs listed under it. To pause, resume, edit or delete
it, see [Manage your schedules](/docs/netdata-ai/insights/scheduled-reports.md#manage-your-schedules).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md)
- [Investigations](/docs/netdata-ai/investigations/index.md)
- [Custom Investigations](/docs/netdata-ai/investigations/custom-investigations.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
