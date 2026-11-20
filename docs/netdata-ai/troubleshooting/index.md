# Troubleshooting

Netdata AI starts troubleshooting from the evidence: what was anomalous and what changed in the time window you care about. [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) explains the method. The entry points are:

- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md): how Netdata finds the root cause and the blast radius of an incident
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md): one‑click analysis from any alert
- [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md): interactive, ML‑driven incident investigation, from the Anomalies tab
- [Metric Correlations](/docs/metric-correlations.md): quickly focus on relevant charts for a time window
- [Investigations](/docs/netdata-ai/investigations/index.md): start from a question
- [Netdata MCP](/docs/netdata-ai/mcp/README.md): start from your own AI assistant

Use Alert Troubleshooting to start from an alert with an automated baseline. Pivot to Anomaly Advisor for propagation analysis and to Metric Correlations to narrow the search space across charts.

## Root Cause Analysis

Machine learning scores every metric, the scoring engine ranks what was anomalous and what changed in a time window, and Netdata AI analyzes the ranked evidence. Read this page first to understand what the other tools do.

## Alert Troubleshooting

Generate a report that assesses alert validity, uncovers correlated signals, and proposes a root‑cause hypothesis with supporting evidence. Start from the Alerts tab (`Ask AI`), Insights (`Alert Troubleshooting`), or the link in alert emails.

## Anomaly Advisor

Explore incident timelines visually and see how anomalies cascade across systems, networks and applications. Start from the Anomalies tab in Netdata Cloud.

## Metric Correlations

From any dashboard or time window, surface the charts most related to your selection to speed root cause analysis.

## See also

- [Alerts Automation](/docs/netdata-ai/alerts-automation/alerts-automation.md) (AI‑powered alert creation and suggestions)
- [Investigations](/docs/netdata-ai/investigations/index.md) (ask open‑ended questions with rich context)

