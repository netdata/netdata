# Troubleshooting

Netdata AI starts troubleshooting from the evidence: what was anomalous and what changed in the time window you care
about. [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) explains the method. You start each of the tools below
yourself; with the [AI SRE](/docs/netdata-ai/ai-sre.md), the same investigations start automatically.

| You have | Start with | What it does |
|---|---|---|
| An alert | [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md) | **Ask AI** on the alert starts an Alert Investigation: a report on whether the alert was real, its cause, its impact and the next steps. |
| A feeling that something is wrong, and no alert | [Anomalies tab](/docs/ml-ai/anomaly-advisor.md) | **Findings** lists the periods when many metrics of a node turned anomalous together. Select one to see the affected nodes and the ranked metrics. |
| A spike on a chart | [Metric Correlations](/docs/metric-correlations.md) | Highlight the window on a chart in the Metrics tab; the dashboard is filtered to the metrics that changed the most. |
| A question | [Investigations](/docs/netdata-ai/investigations/index.md) | Describe what you want to know and get a researched report. |
| Your own AI assistant | [Netdata MCP](/docs/netdata-ai/mcp/README.md) | Your assistant queries metrics, logs and alerts, and gets the same anomaly ranking. |

## How the tools fit together

- Read [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) first: machine learning scores every metric, the
  scoring engine ranks what was anomalous and what changed in a time window, and Netdata AI analyzes the ranked
  evidence.
- From an alert, **Ask AI** gives you a report. Open the [Anomalies tab](/docs/ml-ai/anomaly-advisor.md) on the same
  window to see which nodes were affected and in which order.
- In the Anomalies tab and in Metric Correlations, **Ask AI** and **AI Analysis** hand the ranked evidence to a
  conversation with Netdata AI, where you continue with your own questions.

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md): reports on a period, on demand or on a schedule.
- [Alerts Automation](/docs/netdata-ai/alerts-automation/alerts-automation.md): describe an alert and let Netdata AI
  write it.
