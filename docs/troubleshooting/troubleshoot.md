# AI-Powered Alert Troubleshooting

## Overview

When an alert fires, you can use AI to generate a detailed troubleshooting report that analyzes whether the alert requires immediate action or is just noise. The report is an AI Investigation. Its agents start from the alert, read its history and the metric it watches, check which nodes and contexts were the most anomalous around the alert when that helps, and read metrics, processes, logs and alert history. You get the report within minutes.

![Ask AI from Alerts](https://raw.githubusercontent.com/netdata/docs-images/refs/heads/master/netdata-cloud/netdata-ai/alert-troubleshoot-1.png)

### Key Benefits

- **Save hours of manual investigation** - Skip the initial data collection and correlation work
- **Reduce alert fatigue** - Quickly identify false positives versus legitimate issues
- **Get actionable guidance** - Receive specific next steps based on the analysis
- **Start from insight, not zero** - Begin troubleshooting with a comprehensive baseline analysis

### How It Works

**Ask AI** on an alert starts an AI Investigation. A group of AI agents, each with its own specialty, works on it under a manager agent:

1. **Alert Analysis** - The agents start from the alert. They read the alert, its transitions over the previous 12 hours and the metric it watches, to determine if it's a transient false positive or legitimate issue
2. **Evidence Around the Alert** - When it helps, the agents check which nodes and which contexts were the most anomalous around the alert. For an alert that explains itself, such as a full disk, they do not need to. They also read metrics, processes, logs and the alert history
3. **Root Cause Hypothesis** - Provides a summary of findings and suggests likely root causes, pointing you to the most relevant metrics or dimensions

For the method behind this, see [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md).

### Starting an Alert Investigation

You can start an alert investigation from the alert itself, from **AI Insights**, or from the alert email. With the [AI SRE](/docs/netdata-ai/ai-sre.md), the same investigation starts automatically.

#### From the Alert

On the Alerts tab, click the AI icon of the alert (its tooltip is "Ask AI to troubleshoot this alert"), or click **Ask AI** in the alert's details panel or on the alert page. Then confirm with **Yes**. The dialog lists any earlier reports for the same alert.

<!--

![Alert tab with Ask AI button highlighted](screenshot-alerts-tab-ask-ai.png)

-->

#### From AI Insights

1. Open the **Troubleshoot** menu, then **AI Insights**
2. Under **Investigations**, select **Alert Investigation**
3. Select an alert in the table and click **Troubleshoot selected alert**

<!--

![AI Insights showing Alert Troubleshooting option](screenshot-insights-alert-troubleshooting.png)

-->

#### From Alert Notifications

When you receive an alert email, click **Troubleshoot Alert with AI**. The link opens the alert in Netdata Cloud, where **Ask AI** starts the investigation.

<!--

![Email notification with Troubleshoot with AI link](screenshot-email-troubleshoot-link.png)

-->

### Understanding Your Report

Reports are ready in about two minutes. Once complete:

- The report is listed in the alert's **Reports** tab, and the alert's row shows how many reports it has
- The report is kept in **AI Insights**, in the reports list under **Alert Investigation**
- You receive an email notification with the analysis summary

![Alert Troubleshooting report example](https://raw.githubusercontent.com/netdata/docs-images/refs/heads/master/netdata-cloud/netdata-ai/alert-troubleshoot-report.png)

### Access and Availability

- Available in Netdata Cloud Spaces on a paid plan, including the trial
- Alert troubleshooting is an AI Investigation. AI Investigations are bought per investigation or as an annual bundle
- AI conversations are included in the Business plan for every user, subject to fair use

See the [pricing page](https://www.netdata.cloud/pricing/).

:::note
Track usage from `Settings → Plan & Billing`.
:::
