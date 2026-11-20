# Netdata AI

Netdata AI is a set of analysis and troubleshooting capabilities built into Netdata Cloud. It turns high‑fidelity telemetry into explanations, timelines, and recommendations so teams resolve issues faster and document decisions with confidence.

![Netdata AI overview](https://raw.githubusercontent.com/netdata/docs-images/refs/heads/master/netdata-cloud/netdata-ai/netdata-ai.png)

## Why it’s accurate and powerful

- Per‑second granularity: Every Netdata Agent collects metrics at 1‑second resolution, preserving short‑lived spikes and transient behavior.
- On‑device ML: Unsupervised models run on every agent, continuously scoring anomalies for every metric with zero configuration. Clusters of anomalies reveal dependencies that would otherwise go unnoticed, show how problems cascade across systems, networks and applications, can identify issues before they become outages, steer root cause analysis with data, and surface the actual impact of failures.
- Evidence‑based correlation: Netdata’s correlation engine relates metrics, anomalies, and events across nodes to form defendable root‑cause hypotheses.
- Full context: Reports and investigations combine statistical summaries, anomaly timelines, alert history, and dependency information.

## Capabilities

### 1) Conversations

[Real-Time Conversations](/docs/netdata-ai/conversations.md) provide a live, interactive dialogue with Netdata AI. Ask rapid-fire questions, explore hypotheses, and get instant visualizations (Live Exhibits) embedded directly in the chat. Use Conversations for the exploratory phase of troubleshooting, then pivot to Investigations for comprehensive reports.

### 2) Insights

Generates on‑demand, professional reports (see [AI Insights](/docs/ml-ai/ai-insights.md)):

- [Infrastructure Summary](/docs/netdata-ai/insights/infrastructure-summary.md) – incident timelines, health, and prioritized actions
- [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md) – bottlenecks, contention, and concrete tuning steps
- [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md) – growth projections and exhaustion dates
- [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md) – forensics on unusual behavior and likely causes

Each report includes an executive summary, evidence, and actionable recommendations. Reports are downloadable as PDFs and shareable with your team. You can also [schedule reports](/docs/netdata-ai/insights/scheduled-reports.md).

### 3) Investigations

Ask open‑ended questions ("what changed here?", "why did X regress?") and get a researched answer using your telemetry — see the [Investigations overview](/docs/netdata-ai/investigations/index.md). Launch from Insights → New Investigation. Create [Custom Investigations](/docs/netdata-ai/investigations/custom-investigations.md) and set up [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md).

### 4) Troubleshooting

- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) – how Netdata finds the root cause and the blast radius of an incident, starting from the evidence
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md) – one‑click analysis for any alert with a root‑cause hypothesis and supporting signals
- [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md) – interactive exploration of how anomalies propagate across systems
- [Metric Correlations](/docs/metric-correlations.md) – focus on the most relevant charts for any time window

See the [Troubleshooting overview](/docs/netdata-ai/troubleshooting/index.md).

### 5) Alerts Automation

[Alerts Automation](/docs/netdata-ai/alerts-automation/alerts-automation.md) uses AI to suggest, generate, and test alert configurations. Describe what you want to monitor in plain English, and the AI generates the complete alert definition, tests it against historical data to show how it would have triggered, and lets you deploy it to your nodes — no need to learn alert configuration syntax or manually tune thresholds.

### 6) Anomaly Detection

Local, unsupervised ML runs on every agent, learning normal behavior and scoring anomalies for all metrics in real time. Anomaly ribbons appear on charts, and historical scores are stored alongside metrics for analysis. See [ML Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md), configure via [ML Configuration](/src/ml/ml-configuration.md), and review methodology in [ML Accuracy](/docs/ml-ai/ml-anomaly-detection/ml-accuracy.md).

### 7) MCP (Model Context Protocol)

Connect AI clients to Netdata’s MCP server to bring live observability into natural‑language workflows and optional automation. Options include [MCP](/docs/netdata-ai/mcp/README.md), [Chat with Netdata](/docs/netdata-ai/mcp/ai-chat-netdata.md), and [Supported AI Clients](/docs/netdata-ai/mcp/mcp-clients/ai-devops-copilot.md) like Claude Desktop, Cursor, VS Code, JetBrains IDEs, Claude Code, Gemini CLI, and the Netdata Web Client. Netdata Cloud can also act as an MCP client that connects to your own tools — see [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md).

### 8) Infrastructure Knowledge

[Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md) is what Netdata AI knows about *your* environment that telemetry cannot show: service tiers, ownership, known behaviours, SLOs. Write it down in a shared document, or simply tell Netdata AI in a conversation and let it remember — every conversation, investigation, and report uses it.

## Usage and cost

- AI conversations are included in the Business plan for every user, subject to fair use.
- Each Insights report, investigation, scheduled report, or alert troubleshooting run is an AI Investigation. AI Investigations are bought per investigation or as an annual bundle.
- See the [pricing page](https://www.netdata.cloud/pricing/). Track usage from Settings → Usage & Billing.

## Note

- No model training on your data: information is used only to generate your outputs.
- Despite our best efforts to eliminate inaccuracies, AI responses may sometimes be incorrect, please think carefully before making important changes or decisions.
