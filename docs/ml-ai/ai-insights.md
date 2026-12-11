# AI Insights

**AI Insights** is the tab of Netdata Cloud where Netdata AI writes reports from your telemetry. You pick a report type
and a period, select nodes of the room, and Netdata AI investigates the data and returns a written report with charts
and next steps in about two minutes.

Open it from **AI Insights** in the **Troubleshoot** menu of a room. Reports are kept in the tab and sent by email. You
can download and share a report, continue it in a conversation, and run most report types on a schedule.

<!-- SCREENSHOT: AI Insights overview with the report cards, including Change Impact, and the sidebar list -->

## Reports, investigations and conversations

Netdata AI answers with a report or in a conversation. Reports come in two groups in the AI Insights tab, **Insights**
and **Investigations**.

| Use | When | What you get | Start it from |
|---|---|---|---|
| Insights reports | A standard review of a period or of a change: health, anomalies, performance, capacity, impact of a deploy | A report with fixed sections in about two minutes, kept in AI Insights and emailed | A card or a sidebar button under **Insights** |
| [Investigations](/docs/netdata-ai/investigations/index.md) | A specific alert, or a question in your own words | A report built for that alert or question, delivered the same way | **Alert Investigation** or **New Investigation** in AI Insights; **Ask AI** on an alert ([Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md)) |
| [Conversations](/docs/netdata-ai/conversations.md) | Quick, interactive questions and follow-ups | Answers in the chat, with charts and logs, as you ask | **Ask Netdata AI** in the top bar (Ctrl+I, or Cmd+I on a Mac) |

**Add to conversation** continues a report in a conversation, and **Generate report** in the
**+** menu of a conversation lets Netdata AI start an investigation report.

## Report types

The overview of the tab, "Insights and investigations", shows one card per type, in two groups.

| Report | What it answers | You choose | Schedule | Read more |
|---|---|---|---|---|
| Anomaly Analysis | Which metrics were most anomalous, when, and the likely causes | **Interval**, **Metric Categories**, **Selected Nodes** | Yes | [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md) |
| Capacity Planning | When resources will run out over the forecast period, and where to rebalance or right-size | **Forecast Period**, **Resource Types**, **Selected Nodes** | Yes | [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md) |
| Infrastructure Summary | The health of the nodes, alerts and key resource metrics over a period, with action items | **Interval**, **Selected Nodes** | Yes | [Infrastructure Summary](/docs/netdata-ai/insights/infrastructure-summary.md) |
| Performance Optimization | Bottlenecks, over- and under-used resources, and fixes | **Interval**, **Focus Areas**, **Selected Nodes** | Yes | [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md) |
| Change Impact | Whether a deploy or other change made things better or worse, what moved, and the likely cause in the change | **Window**, **Change**, **Repositories**, **Selected Nodes** | No | [Change Impact](#change-impact) below |
| Alert Investigation | Whether an alert was real, its cause, impact and remediation | One alert from the table | No | [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md) |
| Investigation (card **Automated Troubleshooting & RCA**, button **New Investigation**) | Any question you describe | Your description | Yes | [Investigations](/docs/netdata-ai/investigations/index.md) |

The first five types are in the **Insights** group; the last two are in the **Investigations** group.

Anomaly Analysis covers the last 6 hours to the last 7 days. Infrastructure Summary covers the last 24 hours to the
last month. Performance Optimization covers the last 24 hours to the last quarter. Capacity Planning forecasts 3
months to 2 years ahead. Each of these periods ends when the report runs.

### Change Impact

Change Impact compares a window before one change with a window after it. **Window** sets the length: 30 minutes,
1 hour (the default), 3 hours, 6 hours or 24 hours. For **Change**, pick a deploy, merged pull request, release,
pipeline, change event or ticket listed from your MCP Connections (GitHub, GitLab, PagerDuty, Jira), from the last
24 hours, 3 days, 7 days or 30 days. You can also use **Enter a time** or **Paste a link**. **Repositories** narrows
the list. **Selected Nodes** is optional; when empty, the report uses all nodes of the room.

The report opens with one verdict: **Regressed**, **Improved**, **No measurable impact** or **Inconclusive**. It
compares anomalies, key metrics, alert transitions and logs in both windows, reads what the change contained through
the connection, and rates the likely cause high, medium or low. When you enter only a time, the report measures what
moved at that time. See [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md).

## Generate a report

1. Open the room that holds the nodes, then **AI Insights** in the **Troubleshoot** menu.
2. Click **Generate report** on a card, or a report button in the sidebar.
3. Fill in the form. Every field is required, except **Repositories** and **Selected Nodes** in Change Impact.
   **Selected Nodes** lists the room's nodes, with search and **Select all**.
4. Click **Generate**. **Schedule**, next to it, opens **Schedule Report** to run the report on a recurring schedule
   instead (see [Run reports on a schedule](#run-reports-on-a-schedule)).
5. The report takes about two minutes. It appears in the sidebar list, a notice says "A new report has been generated!",
   and you get it by email.

For an Alert Investigation, select an alert in the table and click **Troubleshoot selected alert**. For an
Investigation, describe what you want to know in the text box and press Enter. Netdata AI may ask clarifying
questions first.

The sidebar shows each report's status: **Pending**, **Processing**, **Completed** or **Failed**. **Show**
switches between Recents and All; **Group by**, **Filter by nodes** and **Search insights** find older reports.

## What every report contains

- **Scope**: the room you are in, with all its nodes or the ones you select.
- **Sections**: an **Executive Summary** first (a one-line verdict, 3-5 key findings, the impact or outlook), then 4-6
  sections ordered by severity, and recommendations or next steps at the end. A table of contents sits on the left.
- **Evidence**: charts drawn from your data, live Netdata charts with **Open in Metrics** (opens the node or overview
  page at the chart's time range), tables, timelines, and log views from systemd journal and Windows event logs.
- **Graded causes**: statements about causes are marked Confirmed, Likely, Possible or Unknown. The method is described
  in [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).

## Work with a report

The toolbar of a completed report has these actions:

- **Download**: saves a PDF file named "Netdata Insights - " followed by the report name.
- **Share**: emails the report to members of the room who can read reports, with a message of up to 2,000
  characters. **Copy URL** copies its link.
- **Add to conversation**: opens Netdata AI with the report attached, to ask follow-up questions. To ask about one
  passage, select text in the report and click **Start a conversation**.
- "Schedule report" (clock icon): runs the same report on a schedule.
- **Delete**: removes the report.

A failed report offers only **Add to conversation** and **Delete**.

When a report is ready, the person who generated it gets an email with its summary. Scheduled runs go to the
recipients chosen in the schedule. Alert investigations are also listed in the alert's **Reports** tab.

## Run reports on a schedule

**Schedule** on the form, **Schedule** in the investigation text box, or the clock icon on a completed report opens
**Schedule Report**. Set a **Report name**, a **Start date**, a **Recurrence pattern**, and the recipients under **Email
Notifications**. Reports run on a recurring schedule (daily, weekly, monthly, yearly or custom); times use your
browser's UTC offset. Each run appears under the schedule in AI Insights and is emailed to the recipients.

Anomaly Analysis, Capacity Planning, Infrastructure Summary, Performance Optimization and Investigation can be
scheduled. Alert Investigation and Change Impact run on demand. See
[Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md) and
[Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), the same reports and investigations start automatically, around the
clock.

## How Netdata AI builds a report

- An AI agent queries the nodes of the room through Netdata Cloud, step by step: metrics, anomaly rates, alerts and
  their transitions, logs, and live read-only information from the nodes.
- Capacity Planning, Change Impact and investigations use a lead agent that hands parts of the work to specialists
  for system, processes, services, logs, alerts and forecasting. The lead agent decides the conclusions.
- Capacity forecasts come from Netdata's forecast service. Results from the forecast model are labelled
  "Model-confirmed"; projections beyond the model's range are labelled "Extrapolated".
- Every report reads your Space's [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md) first.
- Change Impact and Investigation can read your MCP Connections, read-only.
- A scheduled run can read the previous run's report, so it can report what changed since that run.

## Who can use it

- Admins, managers, members and troubleshooters generate, share and delete reports. Observers read them.
- Reports belong to the room: everyone in the room who can read reports sees all its reports.

Insights reports and investigations are AI Investigations. AI conversations are included in the Business plan for
every user, subject to fair use. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [Infrastructure Summary](/docs/netdata-ai/insights/infrastructure-summary.md): health, alerts and resources
- [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md): bottlenecks and fixes
- [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md): forecasts and right-sizing
- [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md): the most anomalous metrics and likely causes
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md): recurring reports and their recipients
- [Investigations](/docs/netdata-ai/investigations/index.md): reports for questions in your own words
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md): investigate one alert with Ask AI
- [Conversations](/docs/netdata-ai/conversations.md): interactive questions to Netdata AI
- [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md): your Space's context, read first
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md): change sources for Change Impact and Investigation
- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md): the method behind the anomaly evidence
