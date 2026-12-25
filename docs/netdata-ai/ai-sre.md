# AI SRE

The AI SRE is Netdata AI working on its own: it starts the same investigations your team starts by hand,
automatically and around the clock. Every capability it uses is available to your team in Netdata AI; the
difference is who starts the work. The AI SRE works for a Space and assists your engineers.

## The same investigations, started automatically

Without the AI SRE, a person starts each investigation:

- **Click Ask AI on an alert.** The alert email links to the alert in Netdata Cloud, where Ask AI starts the
  investigation. See [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md).
- **Click Ask AI on a Finding**, or on a window you highlight, in the Anomalies tab. See
  [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md).
- **Click AI Analysis** on a time range you highlight on any chart. See
  [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).
- **Generate an Insights report.** See [AI Insights](/docs/ml-ai/ai-insights.md).
- **Ask Netdata AI in a conversation.** See [Conversations](/docs/netdata-ai/conversations.md).
- **Ask your own AI assistant**, connected to Netdata through MCP. See [Netdata MCP](/docs/netdata-ai/mcp/README.md).

Your team can also put investigations and reports on a schedule: daily, weekly, monthly, yearly or
custom. Each scheduled run delivers its report to **AI Insights** and by email. See
[Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md) and
[scheduled reports](/docs/netdata-ai/insights/scheduled-reports.md).

Investigation reports arrive in about two minutes. They are kept in **AI Insights** and sent by email, and a report
started from an alert is also listed in that alert's **Reports** tab. Ask AI in the Anomalies tab and AI Analysis on a
chart answer inside a conversation with Netdata AI. An engineer can continue any report in a conversation with **Add to
conversation**.

With the AI SRE, the same investigations start automatically, around the clock.

## Evidence first

Netdata knows. The AI explains. Netdata works out what was abnormal and what changed before any AI model is involved,
and the AI reasons over that evidence.

Machine learning scores every sample of every metric as normal or anomalous, on the Agent or Parent that holds the
data. The verdict is stored with the sample, so an anomaly rate exists for any metric and any window of the retained
history. The Anomalies tab lists Findings: the periods when many metrics of a node turned anomalous together, whether
or not an alert fired. For the window under investigation, a scoring engine ranks every metric of the selected nodes
by anomaly rate and by change against a baseline.

Before the AI is asked anything, Netdata assembles an evidence package: the two rankings per node, definitions and a
per-node timeline. The model starts from what the data show, not from a checklist of usual suspects. The AI checks its
theories against metrics, logs, alerts and live system information, and grades each statement about a cause as
confirmed, likely, possible or unknown. It names a root cause when the evidence supports it, and reports working
theories otherwise.

A result covers the root cause, the timeline, the impact (blast radius) and the next steps. For an alert, it also
says whether the alert was real. Netdata AI investigations identify the root cause with
[99.78% accuracy](https://www.netdata.cloud/blog/root-cause-analysis-from-millions-of-metrics/). There is nothing to
configure: no playbooks, no service definitions, no instrumentation. The method is described in
[Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).

## What the AI SRE runs on

The AI SRE uses these capabilities. Each page describes the capability as your team uses it.

| Capability | What it provides | Learn page |
|---|---|---|
| Machine learning anomaly detection | Every metric scored for anomalies as it is collected | [ML anomaly detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md) |
| Root Cause Analysis | The method: Findings, scoring engine, evidence package | [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) |
| Anomaly Advisor (Anomalies tab) | Findings, affected nodes and areas, ranked suspects, Ask AI | [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md) |
| Alert Troubleshooting | An investigation of an alert: real or noise, cause, impact | [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md) |
| Metric Correlations | The metrics that changed most in a window against a baseline | [Metric Correlations](/docs/metric-correlations.md) |
| Investigations | Open questions answered from your telemetry, as a report | [Investigations](/docs/netdata-ai/investigations/index.md) |
| Scheduled Investigations | Your own investigation prompts on a schedule | [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md) |
| AI Insights and scheduled reports | Infrastructure Summary, Anomaly Analysis, Capacity Planning, Performance Optimization, on demand or on a schedule; Change Impact, on demand | [AI Insights](/docs/ml-ai/ai-insights.md), [Scheduled reports](/docs/netdata-ai/insights/scheduled-reports.md) |
| Infrastructure Knowledge | What your team knows that telemetry does not show: tiers, ownership, known behaviors | [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md) |
| Conversations | Questions about your infrastructure answered live from its metrics, logs and alerts | [Conversations](/docs/netdata-ai/conversations.md) |
| Infrastructure Knowledge and AI Memory | What your team knows that telemetry cannot show | [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md) |
| MCP Connections | Context from GitHub, Atlassian, PagerDuty and custom MCP servers, read by Netdata AI during an investigation | [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md) |
| Netdata MCP | Netdata's metrics, logs, alerts and anomaly rankings for the AI assistants your team already uses | [Netdata MCP](/docs/netdata-ai/mcp/README.md) |

## How to get the AI SRE

The AI SRE is offered on request: [contact Netdata](https://www.netdata.cloud/contact-sales/). It runs on Netdata
Cloud and on Netdata Cloud Enterprise On-Prem.

The capabilities it runs on are part of Netdata AI. AI conversations are included in the Business plan for every
user, subject to fair use. AI Investigations are bought per investigation or as an annual bundle. See
[pricing](https://www.netdata.cloud/pricing/).

Read more about the [AI SRE on netdata.cloud](https://www.netdata.cloud/features/aiml/ai-sre/).
