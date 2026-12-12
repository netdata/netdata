# Netdata AI

Netdata AI is the AI of Netdata Cloud. It works from evidence that Netdata produces before any AI model is involved:
machine learning on your Agents and Parents scores every sample of every metric as normal or anomalous, and a scoring
engine ranks the metrics that were anomalous or changed in any time window. Netdata AI reads that evidence, checks its
theories against your metrics, logs and alerts, and explains what happened, what it affected and what to do next.

The [AI SRE](/docs/netdata-ai/ai-sre.md) is Netdata AI working on its own. It starts the same investigations your team
starts by hand, automatically and around the clock. Every capability it uses is in this section; the difference is who
starts the work.

## How it works

Netdata knows. The AI explains. Before the AI is asked anything, Netdata has already worked out what was abnormal and
what changed, with no playbooks, service definitions or instrumentation to set up:

- **Machine learning** scores every sample of every metric as normal or anomalous, on the Agent or Parent that holds
  the data, and stores the verdict with the sample.
- **The scoring engine** ranks the metrics of any time window: the most anomalous, and those that changed the most
  against a baseline.
- **Netdata AI** builds theories from the ranked evidence, checks them against metrics, logs, alerts and live system
  information, and writes the analysis.

A result covers the root cause, the timeline, the impact and the next steps, with each cause graded confirmed, likely,
possible or unknown. Root cause accuracy is 99.78%; see
[how it was measured](https://www.netdata.cloud/blog/root-cause-analysis-from-millions-of-metrics/).

Read more: [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md),
[Machine Learning Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md),
[ML Configuration](/src/ml/ml-configuration.md), [ML Accuracy](/docs/ml-ai/ml-anomaly-detection/ml-accuracy.md).

## What you can do

### An alert fired

- **[Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md)**: click **Ask AI** on the alert; from the alert
  email, **Troubleshoot Alert with AI** opens the alert in Netdata Cloud, where you click **Ask AI**. In about two
  minutes a report says whether the alert was real, the cause, the impact and the next steps; it is kept in
  **AI Insights** and the alert's **Reports** tab and sent by email.

### Something looks wrong, and no alert fired

- **[Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md)**: the **Anomalies** tab, under **Troubleshoot**, lists
  **Findings**: periods when many metrics of a node turned anomalous together, whether or not an alert fired. Select
  one to see the affected nodes and ranked metrics; **Ask AI** hands the evidence to a conversation.
- **[Metric Correlations](/docs/metric-correlations.md)**: highlight a window on a chart to see the metrics that
  changed the most; **AI Analysis** sends the same evidence to a conversation.
- **[Troubleshooting](/docs/netdata-ai/troubleshooting/index.md)**: all the ways to start an investigation, on one page.

### You have a question

- **[Conversations](/docs/netdata-ai/conversations.md)**: click **Ask Netdata AI** in the top bar (Ctrl+I, or Cmd+I on
  a Mac) and get answers from your metrics, logs and alerts, with charts and tables in the reply.
- **[Investigations](/docs/netdata-ai/investigations/index.md)**: click **New Investigation** in the **AI Insights**
  tab, ask an open question, and get a researched report in about two minutes, which you can continue in a
  conversation with **Add to conversation**; see
  [Custom Investigations](/docs/netdata-ai/investigations/custom-investigations.md).

### You need a report, now or on a schedule

- **[AI Insights](/docs/ml-ai/ai-insights.md)**: reports on demand for a time range and a scope:
  [Infrastructure Summary](/docs/netdata-ai/insights/infrastructure-summary.md),
  [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md),
  [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md),
  [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md), and Change Impact for a deploy or a
  configuration change.
- **[Scheduled Reports](/docs/netdata-ai/insights/scheduled-reports.md)** and
  **[Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md)**: run these reports, or
  your own prompt, on a recurring schedule; each run arrives in **AI Insights** and by email.

### You want to use your own AI assistant

- **[Netdata MCP](/docs/netdata-ai/mcp/README.md)**: every Agent, Parent and Netdata Cloud runs an MCP server; your
  assistants query metrics, logs, alerts and Functions, and get the anomaly ranking Netdata AI starts from.
- **[Supported AI Clients](/docs/netdata-ai/mcp/mcp-clients/ai-devops-copilot.md)**: setup guides for each AI client.
- **[Chat with Netdata](/docs/netdata-ai/mcp/ai-chat-netdata.md)**: chat with your systems through the LLM provider
  of your choice, connected to an Agent, Parent or Netdata Cloud.

### You want Netdata AI to know your infrastructure

- **[Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md)**: write what your team knows that
  telemetry cannot show, such as service tiers, ownership, known behaviors and SLOs, in **Your Context**, or tell
  Netdata AI in a conversation and it keeps the fact in **AI Memory**.
- **[MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)**: give Netdata AI read-only access to your team's
  other tools, such as GitHub, Atlassian, PagerDuty and custom MCP servers, so it can read context from them; see the
  [PagerDuty](/docs/netdata-ai/mcp/mcp-connections/pagerduty.md) guide.

### You want to create alerts

- **[Alerts Automation](/docs/netdata-ai/alerts-automation/alerts-automation.md)**: describe the alert in plain
  English; Netdata AI writes the definition, tests it against the node's history, and you deploy it.

## Plans

AI conversations are included in the Business plan for every user, subject to fair use. AI Investigations are bought
per investigation or as an annual bundle. See [pricing](https://www.netdata.cloud/pricing/).
