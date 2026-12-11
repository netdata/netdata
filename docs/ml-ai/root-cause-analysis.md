# Root Cause Analysis

Incident work usually starts with a guess. You see the symptom, you assume a cause, and you look for facts that confirm it or rule it out. This needs someone who knows how the system works, and every wrong guess costs time.

Netdata starts with the evidence. Before anyone forms a theory, it shows what was abnormal and what changed, across every metric of every system, for the time window you care about. Theories are built from that evidence and then checked. This is evidence-first root cause analysis.

Three parts do the work:

- **Machine learning** scores every sample of every metric as normal or anomalous, on the Agent or Parent that holds the data.
- **The scoring engine** ranks all the metrics for any time window: which were the most anomalous, and which changed the most against a baseline.
- **Netdata AI** reads the ranked evidence, builds theories, checks them against metrics, logs, alerts and live system information, and writes the analysis.

## What you get

- **The time windows worth looking at.** The [Anomalies tab](/docs/ml-ai/anomaly-advisor.md) finds the periods when many metrics of a node turned anomalous together, and ranks them. You do not need to know when the problem started.
- **The blast radius of an incident.** For a window, you see which nodes were affected, how strongly, in which order, and which areas of each system were involved.
- **Ranked suspects.** The metrics that were the most anomalous in the window, and the metrics that changed the most against the period just before it. Both lists rank the metrics of the selected nodes and areas, not a set someone chose in advance. Netdata selects the areas that had anomalies, and you can change the selection. **Ask AI** ranks every metric of the selected nodes.
- **A written analysis.** Netdata AI reads the ranked evidence and reports what happened, what was affected, the likely cause or the working theories, what is still unknown, and what to check next.
- **The same evidence for any AI assistant.** The scoring engine is available through MCP, so the assistants your team already uses can start from the same ranking.

## How it works

### 1. Every metric has its own models

Each Agent or Parent trains machine learning models for every metric it holds. With the default settings there are 18 models per metric. Each model is trained on 6 hours of data and one is trained every 3 hours, so together they cover about 54 hours of the metric's behavior.

A sample is marked anomalous only when every model of its metric that can score it agrees. The verdict is stored with the sample, in the same database and with the same retention. Because of this, an anomaly rate exists for any metric, any time window and any point in the retained history. It is computed when you ask for it.

See [Machine Learning Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md) for the details and [ML Accuracy](/docs/ml-ai/ml-anomaly-detection/ml-accuracy.md) for the theoretical false positive rates.

### 2. Every node summarizes its own anomalies

Each node keeps charts that summarize the verdicts of all its metrics:

| Chart | What it holds |
|:------|:--------------|
| `anomaly_detection.dimensions` | How many metrics of the node are anomalous at the same time. |
| `anomaly_detection.anomaly_rate` | The percentage of the node's metrics that are anomalous at the same time. |
| `anomaly_detection.context_anomaly_rate` | The same percentage, for each context (each kind of metric) on the node. |
| `anomaly_detection.detector_events` | Whether the node anomaly rate is at or above the node threshold. With the default settings this is 1%, averaged over 5 minutes. |

These charts are ordinary metrics. They make it cheap to scan a whole infrastructure for the moments when many metrics turned anomalous together.

### 3. The scoring engine ranks every metric for a window

The scoring engine is a query. You give it a time window and a scope (nodes and contexts). It scores every metric in the scope and returns an ordered list of metrics, not time series.

It ranks by:

- **Anomaly rate**: how much of the window each metric was anomalous.
- **Change against a baseline**: how differently each metric behaved in the window compared with a baseline period before it. There are two methods. `KS2` compares how the values move from point to point in the two periods, so it also finds metrics that became erratic while their average stayed the same. `Volume` compares the averages of the two periods, so it finds metrics that went up or down.
- **Variability**: how unstable each metric was in the window (its coefficient of variation).

The scoring engine runs on Agents and Parents, next to the data. Netdata Cloud sends the query to the nodes that hold the data and merges their answers into one ranking.

### 4. Anomalies that happen together show what is connected

When a component fails, the metrics that depend on it change in the same seconds. The metrics that turn anomalous together in a window show what was connected in that incident, including connections nobody documented.

The order shows how the problem spread:

- Nodes that turn anomalous at the same moment point to a shared cause or an external event, such as a network or DNS problem.
- Nodes that turn anomalous one after the other, with delays, point to a cascade: a problem that moves along the dependencies between them.
- One node that turns anomalous alone points to a problem of that node.

### 5. The evidence package

This is the center of the method. When you ask Netdata AI to analyze a window from the Anomalies tab, Netdata first collects an evidence package and only then starts the AI. The model starts from evidence, not from a list of metrics somebody thought of.

For the selected window and nodes, the package holds:

- **Two rankings for every selected node, across all its contexts.** Up to 1,000 metrics that changed the most against the baseline, and up to 1,000 metrics with the highest anomaly rate. The area selection on the screen does not limit this collection.
- **Definitions.** For the contexts and instances that appear in the rankings: what they measure, their units and their labels.
- **A timeline for every node in the rankings.** The number of metrics that were anomalous at the same time, in 12 slices: one before the window, ten inside it and one after it. The slices before and after are each 10% of the window.
- **How the window was chosen.** The window, the baseline period, the selected finding and the detection rule that produced it.

How it is ranked and sized:

- The entries of all nodes are ordered by their score, strongest first.
- The baseline is the period just before the window. It is 4 times the window for windows shorter than one hour, 2 times for windows from one hour to less than six hours, and equal to the window for longer windows.
- The package is limited to 250,000 bytes. It always keeps the 50 strongest entries of each ranking (or all of them when there are fewer), and then extends both rankings as far as the space allows.

What it leaves out:

- Metrics that were neither anomalous nor changed in the window.
- Nodes, contexts and instances that no ranked metric refers to.
- Raw time series. The rankings carry scores. Netdata AI queries the data it needs afterwards.

Missing data stays marked as missing. It is never turned into zeros.

### 6. What Netdata AI does with it

Netdata AI receives the package together with instructions on how to read it. The instructions say that the rankings help identify a potential blast radius, that they do not prove timing or causality on their own, and that the cause may be missing from the data, for example when an application crashed and left gaps.

Netdata AI is asked to report:

- `TL;DR`: the key points.
- `Root Cause`: only when it is confident about it.
- `Timeline`: the chain of events, if one was found.
- `Working Theories`: what may be wrong.
- `Blast Radius`: the systems, containers, applications and services affected.
- `What the data say`: a short description of the evidence.
- `Unknowns`: what would help to identify the cause better.
- `Next Steps`: what to investigate next.

It adapts these sections to the incident, keeps facts apart from inference, and can use its tools to check its strongest theories against your data. The analysis runs in an AI conversation, so you can continue with your own questions.

## Where to start

You start each of these yourself. With the [AI SRE](/docs/netdata-ai/ai-sre.md), the same investigations start automatically, around the clock.

### From the Anomalies tab

Select a finding or highlight a window, then click **Ask AI**. Netdata prepares the evidence package first and hands it to an AI conversation. On the same screen, **Anomaly Analysis** and **Find Changes** show you the rankings directly, without AI. See [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md).

### From an alert

Click **Ask AI** on an alert. This starts an AI Investigation. A group of AI agents, each with its own specialty (system, processes, services, logs, alerts, forecasting), works under a manager agent that decides the root cause.

The agents begin from the alert. They read the alert, its transitions over the previous 12 hours, and the metric it watches over the same period. When it helps, they check which nodes and which contexts were the most anomalous around the alert, and sort the metrics of a context by anomaly rate. For an alert that explains itself, such as a full disk, they do not need to. They also read processes, logs and the alert history where these are relevant.

The report covers the alert, the timeline, the root cause, the impact, whether the alert is a false positive, and remediation when the evidence supports it. The agents grade their statements about causes as confirmed, likely, possible or unknown. See [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md).

### From any AI assistant, through MCP

The MCP server of every Agent and Parent gives AI assistants three tools that query the scoring engine:

| Tool | What it ranks |
|:-----|:--------------|
| `find_anomalous_metrics` | The metrics with the highest anomaly rate in a window. |
| `find_correlated_metrics` | The metrics that changed the most in a window against a baseline. By default the baseline is the period just before the window, 4 times its length. |
| `find_unstable_metrics` | The metrics with the highest variability in a window. |

The Netdata Cloud MCP server gives assistants the anomaly ranking across your whole infrastructure, with the tools `get_anomalous_nodes` and `get_anomalous_contexts`.

See [Netdata MCP](/docs/netdata-ai/mcp/README.md).

### From any chart

Highlight a window on a chart and run [Metric Correlations](/docs/metric-correlations.md). The dashboard is filtered to the metrics that changed the most against the baseline. The **AI Analysis** button next to it collects the same evidence package for the highlighted window and hands it to an AI conversation.

### From a question

Ask an open question in an [Investigation](/docs/netdata-ai/investigations/index.md). Its agents read which nodes and which contexts had the highest anomaly rates, and sort a context's metrics by anomaly rate, when the question needs it.

## What the terms mean here

**Root cause.** The change or failure that started the incident. Netdata ranks the evidence that leads to it. Netdata AI names a root cause only when the evidence supports it, and gives working theories otherwise.

**Blast radius of an incident.** The nodes, areas and metrics that behaved abnormally in the window: which ones, how strongly and in which order. On the Anomalies tab this is the Blast Radius Analysis.

**Blast radius before a change.** What depends on the component you plan to change. For this, use the topology maps, which show observed connections.

**Dependencies found from behavior.** Components whose metrics turn anomalous together. Netdata finds them for the window you ask about, at the time you ask. Nothing is declared in advance.

**Dependencies as observed connections.** The [topology maps](/docs/npm/topology/README.md) show connections that exist now: which process talks to which ([Application Dependency Mapping](/docs/npm/topology/dependency-mapping.md)) and which network device links to which. Use the maps to see what is connected. Use the scoring engine to see what was affected.

**Cascade.** A problem that moves from one component to the next. It appears as nodes turning anomalous one after the other. The Anomalies tab labels such a finding "Possible cross-node cascade".

## What it needs

- Nothing to configure. There are no playbooks to write, no service definitions to maintain and no instrumentation to add.
- Models need data. A metric gets its first anomaly scores after about 15 minutes of data. The full set of models is in place after about 54 hours.

You can add what telemetry cannot show:

- [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md): what your team writes down about the environment, such as service tiers, ownership and known behaviors.
- AI Memory: the facts Netdata AI learned from conversations with your team. It is part of Infrastructure Knowledge.
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md): access to your own systems, such as ticketing, deployment or source code tools, so Netdata AI can check theories against them.

## How to read the evidence

- **A stopped service shows gaps, not anomalies.** A process that crashed sends no data, so it has no anomalous samples. Look for the gap in its metrics and for the anomalies of what depends on it.
- **Behavior seen in the training window is learned as normal.** The models cover about 54 hours. A condition that has lasted that long is part of the normal picture. For such conditions read the metric values and the alerts.
- **Order and co-occurrence are evidence, not proof of causation.** A metric at the top of a ranking may be a cause or an effect. Treat the rankings as leads and confirm the cause in the data.
- **Scores describe one window.** A ranking answers the question for the window and the nodes you selected. Change the window or the nodes and run it again to test another theory.

## Anomaly detection and alerts

Anomaly detection produces evidence by default. An anomalous sample does not change the state of any alert and does not send a notification.

Alerting on anomaly rates is your choice. You write an ordinary alert rule and add the `anomaly-bit` option to its `lookup` line. The rule then evaluates the anomaly rate of the metric instead of its value:

```text
template: ml_5min_cpu_chart
      on: system.cpu
  lookup: average -5m anomaly-bit of *
    calc: $this
   units: %
   every: 30s
    warn: $this > (($status >= $WARNING)  ? (5) : (20))
    crit: $this > (($status == $CRITICAL) ? (20) : (100))
    info: rolling 5min anomaly rate for system.cpu chart
```

Netdata ships one alert on the node anomaly rate, `ml_1min_node_ar`. It is silent by default: it appears on the dashboard and notifies nobody. The stock file `health.d/ml.conf` holds it, together with the example above.

See [Creating Anomaly-Based Health Alerts](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md#creating-anomaly-based-health-alerts) and the [alerts reference](/src/health/REFERENCE.md).

## Cost

AI conversations are included in the Business plan for every user, subject to fair use, and analyzing a finding from the Anomalies tab runs in an AI conversation. AI Investigations, which produce the full report, including the one started from an alert, are bought per investigation or as an annual bundle.

See the [pricing page](https://www.netdata.cloud/pricing/).

## Related pages

- [Anomaly Advisor](/docs/ml-ai/anomaly-advisor.md): the Anomalies tab, step by step.
- [Alert Troubleshooting](/docs/troubleshooting/troubleshoot.md): start from an alert.
- [Metric Correlations](/docs/metric-correlations.md): start from any chart.
- [Investigations](/docs/netdata-ai/investigations/index.md): start from a question.
- [Machine Learning Anomaly Detection](/docs/ml-ai/ml-anomaly-detection/ml-anomaly-detection.md): how the models work.
- [Netdata MCP](/docs/netdata-ai/mcp/README.md): the scoring engine for any AI assistant.
- [Topologies](/docs/npm/topology/README.md): observed connections between systems, applications and network devices.
