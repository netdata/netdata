# Custom Investigations

## Overview

Custom Investigations let you ask open-ended questions about your systems and applications and receive deeply researched reports powered by AI. Unlike traditional dashboards or query languages, this conversational interface analyzes your real-time, high-fidelity data to answer complex operational questions in minutes.

### When to Use Custom Investigations

Create investigations for any scenario where you need deep analysis:

- **Troubleshoot complex issues** - Delegate multiple parallel investigations during incidents
- **Analyze deployment impact** - Understand how new releases affect performance
- **Optimize costs** - Identify underutilized resources and quantify savings
- **Explore trends** - Get summaries of system behavior changes over time

### Creating Effective Investigations

The key to powerful investigations is providing context. Think of it like briefing a teammate—the more details you share, the better the analysis.

#### Example 1: Troubleshooting Service Failures

**Your Request:**

```
Why are my checkout-service pods crashing repeatedly?
```

**Your Context:**

```
- Started after: deployment at 14:00 UTC of version 2.3.1
- Impact: Customer checkout failures, lost revenue ~$X/hour
- Recent changes: Updated payment gateway integration, increased worker threads from 10 to 20
- Error pattern in logs: "connection refused to payment-service:8080", "Java heap space"
- Environment: production / eks-prod-us-east-1
- Related services: payment-service, inventory-service, redis-session-store
```

#### Example 2: Analyzing Deployment Changes

**Your Request:**

```
Compare system metrics before and after the recent user-authentication-service deployment.
```

**Your Context:**

```
- Service: user-authentication-service v2.2.0
- Deployed: 2025-01-24 09:00 UTC
- Changes: Switched from JWT to Redis sessions, added Argon2 password hashing
- Specific concerns: Users reporting intermittent logouts, suspicious increase in redis_connected_clients
- Time windows: 24h before deployment vs 24h after
```

#### Example 3: Cost Optimization

**Your Request:**

```
Identify underutilized nodes for cost optimization.
```

**Your Context:**

```
- Monthly AWS bill: $12K for compute
- Environment: Mixed workloads (prod + staging on same cluster)
- Known issues: Dev environments run 24/7, batch processing nodes idle 20h/day
- Goal: Find $2-3K/month in savings without impacting reliability
```

### Starting a Custom Investigation

You can create investigations in two ways:

#### From the Insights Tab

1. Navigate to the **Insights** tab
2. Click **"New Investigation"**
3. Enter your question and context

#### From Any Alert

Click **"Ask AI"** next to any alert, or use the **"Alert Troubleshooting"** option in the Insights tab. This automatically captures your current context—including the specific alert, timeframe, and affected services. Add your question and any extra context, then start the investigation.

### Getting Your Results

- Reports generate in approximately 2 minutes
- View completed reports in the **Insights** tab
- Receive email notifications when reports are ready

[SCREENSHOT FROM FIRST BLOG POST SHOULD BE PLACED HERE - showing the Insights tab interface]

### Best Practices

1. **Be specific** - Include timeframes, service names, and environments
2. **Add context** - Paste relevant details from tickets, Slack threads, or deployment logs
3. **Set clear goals** - Specify what you're trying to achieve (reduce costs, find root cause, etc.)
4. **Use parallel investigations** - Run multiple investigations simultaneously during incidents

### Access and Availability

- Generally available in Netdata Cloud (Business and Free Trial)
- Custom investigations are AI Investigations. AI Investigations are bought per investigation or as an annual bundle. See the [pricing page](https://www.netdata.cloud/pricing/)

:::note
Track usage from `Settings → Usage & Billing`.
:::

### Scheduling

You can schedule recurring investigations from the `Insights` tab (daily/weekly/monthly). Use this to automate weekly health checks, monthly optimization reviews, or SLO conformance reports.
