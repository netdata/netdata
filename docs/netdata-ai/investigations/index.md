# Investigations

An Investigation answers a question about your infrastructure that you write in your own words. Netdata AI
investigates it across your metrics, anomalies, alerts, logs and live data, and returns a report in **AI Insights**.
On screen, the card is named **Automated Troubleshooting & RCA** and the button is **New Investigation**.

## When to use one

Start an investigation when you have a question of your own about your infrastructure:

- **Troubleshoot a problem.** Why pods keep crashing, where a rise in 5xx errors comes from, what causes high memory
  usage on one node.
- **Analyze a change.** How a deployment, an upgrade or a scaling step affected performance, compared before and
  after.
- **Optimize performance.** Which services need more resources, which nodes sit underused, how container limits
  compare with actual usage.

Use something else when your starting point is different:

| Your starting point | Use |
|---|---|
| An alert that fired | An Alert Investigation: a separate report type, with no description to write. Start it with **Ask AI** on the alert, or with the **Alert Investigation** card in **AI Insights**. The button in the alert email opens the alert in Netdata Cloud, where **Ask AI** starts it. See [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md). |
| A question you want to explore in a chat | A [conversation](/docs/netdata-ai/conversations.md) |
| A report on a period rather than a question of your own | The other report types in [AI Insights](/docs/ml-ai/ai-insights.md) |

## Start an investigation

From **AI Insights**:

1. Open the **Troubleshoot** menu, then **AI Insights**.
2. Click **New Investigation**, or click the **Automated Troubleshooting & RCA** card.
3. In **Start a New Investigation**, describe what you want to know in your own words.
4. Press Enter, or click the send button.

When Netdata needs more detail, it asks up to four clarifying questions first. Answer them in the same box. The form,
the description and the validation step are covered in
[Custom Investigations](/docs/netdata-ai/investigations/custom-investigations.md).

<!-- SCREENSHOT: Start a New Investigation form in AI Insights, with the description box, the example templates and the MCP Connections selector -->

From a conversation:

1. Open the **+** menu and select **Generate report**. The conversation shows **Report mode**.
2. Ask your question. Clarifying questions come back in the chat.

The report is saved in **AI Insights**.

## What it reads

An investigation covers the whole room you start it in. Netdata AI plans the work, splits it across several AI
agents, and brings their findings together in one report. Together they read:

- Metrics from your nodes.
- Anomaly rates per node, context and metric. [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) explains how
  Netdata ranks them.
- Alerts and alert transitions.
- Logs.
- Live Functions on the nodes.
- Topology.
- Your Space's [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md).
- The [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md) you select for this investigation, such as your
  deployment or change history. Netdata uses them read-only.

## What you get

- **A report in AI Insights.** Netdata gives it a short name and has it ready in about two minutes.
- **An email.** When an investigation you started completes, Netdata emails you.
- **Recommended actions.** The report recommends actions; you decide and apply them.
- **Access for your team.** Admins, managers, members and troubleshooters can generate, share and delete
  reports. Observers can read them.

## Schedule it

Use the **Schedule** control in the form to run the same investigation on a schedule, with a new report on each run.
See [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

AI Investigations are bought per investigation or as an annual bundle.
See [pricing](https://www.netdata.cloud/pricing/).

## In this section

- [Custom Investigations](/docs/netdata-ai/investigations/custom-investigations.md): the form, how to write the
  description, validation, and worked examples.
- [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md): run an investigation on
  a schedule.

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md)
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md)
- [Conversations](/docs/netdata-ai/conversations.md)
- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md)
- [Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
